package model

import (
	"fmt"
	"net/url"

	// "strings"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"image/color"
	"time"

	// "errors"

	// FIXME remove
	qrcode "github.com/skip2/go-qrcode"

	"github.com/urnetwork/server"

	"github.com/urnetwork/server/session"
)

type CodeType = string

const (
	CodeTypeAdopt CodeType = "adopt"
	CodeTypeShare CodeType = "share"
)

const NetworkAddLimitTimeout = 30 * time.Minute
const NetworkAddLimit = 10
const AdoptCodeExpireTimeout = 15 * time.Minute

type DeviceAddArgs struct {
	Code string `json:"code"`
}

type DeviceAddResult struct {
	CodeType              CodeType        `json:"code_type,omitempty"`
	Code                  string          `json:"code,omitempty"`
	DeviceName            string          `json:"device_name,omitempty"`
	AssociatedNetworkName string          `json:"associated_network_name,omitempty"`
	ClientId              server.Id       `json:"client_id,omitempty"`
	DurationMinutes       float64         `json:"duration_minutes,omitempty"`
	Error                 *DeviceAddError `json:"error,omitempty"`
}

type DeviceAddError struct {
	Message string `json:"message"`
}

// Adds the device that an adopt or share code names to the caller's network,
// and records the attempt against the network's limit of adds
// (NetworkAddLimit per NetworkAddLimitTimeout). A code the caller's network
// holds already is answered as the add that took it was, and records no
// attempt: a resend of an add whose answer was lost, by the transport or the
// caller's retry, gets the add instead of "Invalid code." and spends nothing
// (owner decision, 2026-12-11). Another network's code is refused as before.
//
// The adds of a network run one after another: each takes the network's add
// lock first, in a read committed transaction, so it counts the attempts the
// add before it recorded and reads the codes it took. Two adds of different
// codes sent together used to count in snapshots taken before either
// recorded, and both passed a limit with room for one. The lock's wait is
// bounded by the main pool's lock bound (server.PgLockTimeout, 2 s); a wait
// past it raises out of the add with nothing written.
func DeviceAdd(
	add *DeviceAddArgs,
	clientSession *session.ClientSession,
) (addResult *DeviceAddResult, returnErr error) {
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		// a rerun starts over
		addResult = nil
		// the first lock this transaction takes, so a waiter for it holds none
		// of the code rows another add of the network updates
		lockAccountActionBudgetsInTx(
			clientSession.Ctx,
			tx,
			[]string{fmt.Sprintf("device-add/v1:%s", clientSession.ByJwt.NetworkId)},
		)
		result, err := tx.Query(
			clientSession.Ctx,
			`
                SELECT
                    device_association_id,
                    code_type
                FROM device_association_code
                WHERE
                    code = $1
            `,
			add.Code,
		)

		var deviceAssociationId *server.Id
		var codeType CodeType

		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(
					&deviceAssociationId,
					&codeType,
				))
			}
		})

		addTime := server.NowUtc()

		if deviceAssociationId != nil {
			addResult = deviceAddHeldInTx(tx, clientSession, add.Code, *deviceAssociationId, codeType, addTime)
			if addResult != nil {
				return
			}
		}

		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
                INSERT INTO device_add_history (
                    network_id,
                    add_time,
                    device_add_id,
                    code,
                    device_association_id
                ) VALUES ($1, $2, $3, $4, $5)
            `,
			clientSession.ByJwt.NetworkId,
			addTime,
			server.NewId(),
			add.Code,
			deviceAssociationId,
		))

		result, err = tx.Query(
			clientSession.Ctx,
			`
                SELECT
                    COUNT(*) AS add_count
                FROM device_add_history
                WHERE
                    network_id = $1 AND
                    $2 <= add_time
            `,
			clientSession.ByJwt.NetworkId,
			addTime.Add(-NetworkAddLimitTimeout),
		)

		var limitExceeded bool

		server.WithPgResult(result, err, func() {
			result.Next()
			var addCount int
			server.Raise(result.Scan(&addCount))
			limitExceeded = (NetworkAddLimit <= addCount)
		})

		if deviceAssociationId == nil || limitExceeded {
			// returnErr = errors.New("TEST limit exceeded")
			return
		}

		switch codeType {
		case CodeTypeAdopt:
			tag := server.RaisePgResult(tx.Exec(
				clientSession.Ctx,
				`
                    UPDATE device_adopt
                    SET
                        owner_network_id = $2,
                        owner_user_id = $3
                    WHERE
                        device_association_id = $1 AND
                        owner_network_id IS NULL AND
                        $4 < expire_time
                `,
				deviceAssociationId,
				clientSession.ByJwt.NetworkId,
				clientSession.ByJwt.UserId,
				addTime,
			))
			if tag.RowsAffected() == 0 {
				// returnErr = errors.New("TEST adopt update")
				return
			}

			result, err := tx.Query(
				clientSession.Ctx,
				`
                    SELECT

                        COALESCE(device_association_name.device_name, device_adopt.device_name) AS device_name,
                        device_adopt.expire_time

                    FROM device_adopt
                    LEFT JOIN device_association_name ON
                        device_association_name.device_association_id = device_adopt.device_association_id AND
                        device_association_name.network_id = $2
                    WHERE
                        device_adopt.device_association_id = $1 AND
                        confirmed = false AND
                        $3 < device_adopt.expire_time
                `,
				deviceAssociationId,
				clientSession.ByJwt.NetworkId,
				addTime,
			)

			addResult = &DeviceAddResult{
				Code:     add.Code,
				CodeType: codeType,
			}

			server.WithPgResult(result, err, func() {
				result.Next()
				var endTime time.Time
				server.Raise(result.Scan(
					&addResult.DeviceName,
					&endTime,
				))
				addResult.DurationMinutes = float64(endTime.Sub(addTime)) / float64(time.Minute)
			})
			return

		case CodeTypeShare:
			tag := server.RaisePgResult(tx.Exec(
				clientSession.Ctx,
				`
                    UPDATE device_share
                    SET
                        guest_network_id = $2
                    WHERE
                        device_association_id = $1 AND
                        guest_network_id IS NULL AND
                        source_network_id != $2
                `,
				deviceAssociationId,
				clientSession.ByJwt.NetworkId,
			))
			if tag.RowsAffected() == 0 {
				// returnErr = errors.New("TEST share update")
				return
			}

			result, err := tx.Query(
				clientSession.Ctx,
				`
                    SELECT

                        COALESCE(device_association_name.device_name, device_share.device_name) AS device_name,
                        device_share.client_id,
                        network.network_name

                    FROM device_share
                    INNER JOIN device_association_code ON
                        device_association_code.device_association_id = device_share.device_association_id
                    LEFT JOIN device_association_name ON
                        device_association_name.device_association_id = device_share.device_association_id AND
                        device_association_name.network_id = $2
                    INNER JOIN network ON
                        network.network_id = device_share.source_network_id
                    WHERE
                        device_share.device_association_id = $1
                `,
				deviceAssociationId,
				clientSession.ByJwt.NetworkId,
			)

			addResult = &DeviceAddResult{
				Code:     add.Code,
				CodeType: codeType,
			}

			server.WithPgResult(result, err, func() {
				result.Next()
				server.Raise(result.Scan(
					&addResult.DeviceName,
					&addResult.ClientId,
					&addResult.AssociatedNetworkName,
				))
			})
			return

		default:
			return
		}
	}, server.TxReadCommitted)

	if addResult == nil && returnErr == nil {
		// returnErr = errors.New("TEST default")
		addResult = &DeviceAddResult{
			Error: &DeviceAddError{
				Message: "Invalid code.",
			},
		}
		return
	}

	return
}

// The answer to an add of a code the caller's network holds already, as the
// add that took the code answered it, or nil when the network does not hold
// it: an adopt code the network adopted, until the adoption expires, or a share
// code the network is the guest of.
func deviceAddHeldInTx(
	tx server.PgTx,
	clientSession *session.ClientSession,
	code string,
	deviceAssociationId server.Id,
	codeType CodeType,
	addTime time.Time,
) (addResult *DeviceAddResult) {
	networkId := clientSession.ByJwt.NetworkId
	switch codeType {
	case CodeTypeAdopt:
		result, err := tx.Query(
			clientSession.Ctx,
			`
                SELECT

                    COALESCE(device_association_name.device_name, device_adopt.device_name) AS device_name,
                    device_adopt.expire_time

                FROM device_adopt
                LEFT JOIN device_association_name ON
                    device_association_name.device_association_id = device_adopt.device_association_id AND
                    device_association_name.network_id = $2
                WHERE
                    device_adopt.device_association_id = $1 AND
                    device_adopt.owner_network_id = $2 AND
                    $3 < device_adopt.expire_time
            `,
			deviceAssociationId,
			networkId,
			addTime,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				addResult = &DeviceAddResult{
					Code:     code,
					CodeType: codeType,
				}
				var endTime time.Time
				server.Raise(result.Scan(
					&addResult.DeviceName,
					&endTime,
				))
				addResult.DurationMinutes = float64(endTime.Sub(addTime)) / float64(time.Minute)
			}
		})
	case CodeTypeShare:
		result, err := tx.Query(
			clientSession.Ctx,
			`
                SELECT

                    COALESCE(device_association_name.device_name, device_share.device_name) AS device_name,
                    device_share.client_id,
                    network.network_name

                FROM device_share
                LEFT JOIN device_association_name ON
                    device_association_name.device_association_id = device_share.device_association_id AND
                    device_association_name.network_id = $2
                INNER JOIN network ON
                    network.network_id = device_share.source_network_id
                WHERE
                    device_share.device_association_id = $1 AND
                    device_share.guest_network_id = $2
            `,
			deviceAssociationId,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				addResult = &DeviceAddResult{
					Code:     code,
					CodeType: codeType,
				}
				server.Raise(result.Scan(
					&addResult.DeviceName,
					&addResult.ClientId,
					&addResult.AssociatedNetworkName,
				))
			}
		})
	}
	return
}

type DeviceCreateShareCodeArgs struct {
	ClientId   server.Id `json:"client_id"`
	DeviceName string    `json:"device_name,omitempty"`
}

type DeviceCreateShareCodeResult struct {
	ShareCode string                      `json:"share_code,omitempty"`
	Error     *DeviceCreateShareCodeError `json:"error,omitempty"`
}

type DeviceCreateShareCodeError struct {
	Message string `json:"message"`
}

func DeviceCreateShareCode(
	createShareCode *DeviceCreateShareCodeArgs,
	clientSession *session.ClientSession,
) (createShareCodeResult *DeviceCreateShareCodeResult, returnErr error) {
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		// verify that the client id is owned by this network
		result, err := tx.Query(
			clientSession.Ctx,
			`
                SELECT
                    active
                FROM network_client
                WHERE
                    network_id = $1 AND
                    client_id = $2
            `,
			clientSession.ByJwt.NetworkId,
			createShareCode.ClientId,
		)

		active := false

		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&active))
			}
		})

		if !active {
			createShareCodeResult = &DeviceCreateShareCodeResult{
				Error: &DeviceCreateShareCodeError{
					Message: "Invalid client.",
				},
			}
			return
		}

		// TODO: use fewer words from a larger dictionary
		// use 6 words from bip39 as the code (64 bits)
		shareCode, err := newCode()
		if err != nil {
			returnErr = err
			return
		}

		deviceAssociationId := server.NewId()

		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
                INSERT INTO device_association_code (
                    device_association_id,
                    code,
                    code_type
                ) VALUES ($1, $2, $3)
            `,
			deviceAssociationId,
			shareCode,
			CodeTypeShare,
		))

		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
                INSERT INTO device_share (
                    device_association_id,
                    device_name,
                    source_network_id,
                    client_id
                ) VALUES ($1, $2, $3, $4)
            `,
			deviceAssociationId,
			createShareCode.DeviceName,
			clientSession.ByJwt.NetworkId,
			createShareCode.ClientId,
		))

		createShareCodeResult = &DeviceCreateShareCodeResult{
			ShareCode: shareCode,
		}
		return
	})

	return
}

type DeviceShareCodeQRArgs struct {
	ShareCode string `json:"share_code"`
}

type DeviceShareCodeQRResult struct {
	PngBytes []byte `json:"png_bytes"`
}

func DeviceShareCodeQR(
	shareCodeQR *DeviceShareCodeQRArgs,
	clientSession *session.ClientSession,
) (*DeviceShareCodeQRResult, error) {
	addUrl := fmt.Sprintf(
		"https://app.bringyour.com/?add=%s",
		url.QueryEscape(shareCodeQR.ShareCode),
	)

	pngBytes, err := qrPngBytes(addUrl)
	if err != nil {
		return nil, err
	}

	return &DeviceShareCodeQRResult{
		PngBytes: pngBytes,
	}, err
}

type DeviceShareStatusArgs struct {
	ShareCode string `json:"share_code"`
}

type DeviceShareStatusResult struct {
	Pending               bool                    `json:"pending,omitempty"`
	AssociatedNetworkName string                  `json:"associated_network_name,omitempty"`
	Error                 *DeviceShareStatusError `json:"error,omitempty"`
}

type DeviceShareStatusError struct {
	Message string `json:"message"`
}

// The share's source network polls it to learn which network added its device
// before it confirms the share (DeviceConfirmShare). Only the source is
// answered: the answer names the guest network, so any other network, the
// guest included, is answered as for an unknown code.
func DeviceShareStatus(
	shareStatus *DeviceShareStatusArgs,
	clientSession *session.ClientSession,
) (shareStatusResult *DeviceShareStatusResult, returnErr error) {
	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			clientSession.Ctx,
			`
                SELECT
                    device_share.confirmed,
                    network.network_name
                FROM device_share
                LEFT JOIN network ON
                    network.network_id = device_share.guest_network_id
                INNER JOIN device_association_code ON
                    device_association_code.device_association_id = device_share.device_association_id AND
                    device_association_code.code = $1 AND
                    device_association_code.code_type = $2
                WHERE
                    device_share.source_network_id = $3
            `,
			shareStatus.ShareCode,
			CodeTypeShare,
			clientSession.ByJwt.NetworkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				shareStatusResult = &DeviceShareStatusResult{}
				var confirmed bool
				var networkName *string
				server.Raise(result.Scan(
					&confirmed,
					&networkName,
				))
				shareStatusResult.Pending = !confirmed
				if networkName != nil {
					shareStatusResult.AssociatedNetworkName = *networkName
				}
			} else {
				shareStatusResult = &DeviceShareStatusResult{
					Error: &DeviceShareStatusError{
						Message: "Invalid share code.",
					},
				}
			}
		})
	})

	return
}

type DeviceConfirmShareArgs struct {
	ShareCode             string `json:"share_code"`
	AssociatedNetworkName string `json:"associated_network_name,omitempty"`
}

type DeviceConfirmShareResult struct {
	AssociatedNetworkName string                   `json:"associated_network_name,omitempty"`
	Error                 *DeviceConfirmShareError `json:"error,omitempty"`
}

type DeviceConfirmShareError struct {
	Message string `json:"message"`
}

func DeviceConfirmShare(
	confirmShare *DeviceConfirmShareArgs,
	clientSession *session.ClientSession,
) (confirmShareResult *DeviceConfirmShareResult, returnErr error) {
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			clientSession.Ctx,
			`
                SELECT
                    device_association_id
                FROM device_association_code
                WHERE
                    code = $1 AND
                    code_type = $2
            `,
			confirmShare.ShareCode,
			CodeTypeShare,
		)

		var deviceAssociationId *server.Id

		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&deviceAssociationId))
			}
		})

		if deviceAssociationId == nil {
			return
		}

		tag := server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
                UPDATE device_share
                SET
                    confirmed = true
                FROM network
                WHERE
                    device_share.device_association_id = $1 AND
                    network.network_name = $2 AND
                    device_share.guest_network_id = network.network_id AND
                    device_share.source_network_id = $3 AND
                    device_share.confirmed = false
            `,
			deviceAssociationId,
			confirmShare.AssociatedNetworkName,
			clientSession.ByJwt.NetworkId,
		))
		if tag.RowsAffected() == 0 {
			return
		}

		confirmShareResult = &DeviceConfirmShareResult{
			AssociatedNetworkName: confirmShare.AssociatedNetworkName,
		}
		return
	})

	if confirmShareResult == nil && returnErr == nil {
		confirmShareResult = &DeviceConfirmShareResult{
			Error: &DeviceConfirmShareError{
				Message: "Invalid code.",
			},
		}
		return
	}

	return
}

type DeviceCreateAdoptCodeArgs struct {
	DeviceName string `json:"device_name"`
	DeviceSpec string `json:"device_spec"`
}

type DeviceCreateAdoptCodeResult struct {
	AdoptCode       string                      `json:"adopt_code,omitempty"`
	AdoptSecret     string                      `json:"adopt_secret,omitempty"`
	DurationMinutes float64                     `json:"duration_minutes,omitempty"`
	Error           *DeviceCreateAdoptCodeError `json:"error,omitempty"`
}

// MarshalJSON dual-emits the deprecated `share_code` alias alongside the spec
// field `adopt_secret` during the rename migration.
func (r DeviceCreateAdoptCodeResult) MarshalJSON() ([]byte, error) {
	type alias DeviceCreateAdoptCodeResult
	b, err := json.Marshal(alias(r))
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if v, ok := m["adopt_secret"]; ok {
		m["share_code"] = v
	}
	return json.Marshal(m)
}

type DeviceCreateAdoptCodeError struct {
	Message string `json:"message"`
}

// Creates an adopt code and its secret for anyone, within the adopt code
// budgets of the caller's client network and of all callers
// (device_adopt_code_limit.go). A request over them is refused with a 429 and
// stores nothing.
func DeviceCreateAdoptCode(
	createAdoptCode *DeviceCreateAdoptCodeArgs,
	clientSession *session.ClientSession,
) (*DeviceCreateAdoptCodeResult, error) {
	return deviceCreateAdoptCode(createAdoptCode, clientSession, server.NowUtc(), DefaultDeviceAdoptCodeLimitSettings())
}

// DeviceCreateAdoptCode with the budgets' clock, now, and settings.
func deviceCreateAdoptCode(
	createAdoptCode *DeviceCreateAdoptCodeArgs,
	clientSession *session.ClientSession,
	now time.Time,
	limitSettings *DeviceAdoptCodeLimitSettings,
) (createAdoptCodeResult *DeviceCreateAdoptCodeResult, returnErr error) {
	if err := checkDeviceAdoptCodeLimit(clientSession, now, limitSettings); err != nil {
		return nil, err
	}
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		createTime := server.NowUtc()
		expireTime := createTime.Add(AdoptCodeExpireTimeout)

		deviceAssociationId := server.NewId()

		// TODO: use fewer words from a larger dictionary
		// use 6 words from bip39 as the code (64 bits)
		adoptCode, err := newCode()
		if err != nil {
			returnErr = err
			return
		}

		// 128 bits
		adoptSecretBytes := make([]byte, 128)
		if _, err := rand.Read(adoptSecretBytes); err != nil {
			returnErr = err
			return
		}
		adoptSecret := hex.EncodeToString(adoptSecretBytes)

		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
                INSERT INTO device_association_code (
                    device_association_id,
                    code,
                    code_type
                ) VALUES ($1, $2, $3)
            `,
			deviceAssociationId,
			adoptCode,
			CodeTypeAdopt,
		))

		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
                INSERT INTO device_adopt (
                    device_association_id,
                    adopt_secret,
                    device_name,
                    device_spec,
                    create_time,
                    expire_time
                ) VALUES ($1, $2, $3, $4, $5, $6)
            `,
			deviceAssociationId,
			adoptSecret,
			createAdoptCode.DeviceName,
			createAdoptCode.DeviceSpec,
			createTime,
			expireTime,
		))

		createAdoptCodeResult = &DeviceCreateAdoptCodeResult{
			AdoptCode:       adoptCode,
			AdoptSecret:     adoptSecret,
			DurationMinutes: float64(expireTime.Sub(createTime)) / float64(time.Minute),
		}
	})

	return
}

type DeviceAdoptCodeQRArgs struct {
	AdoptCode string `json:"share_code"`
}

type DeviceAdoptCodeQRResult struct {
	PngBytes []byte `json:"png_bytes"`
}

func DeviceAdoptCodeQR(
	adoptCodeQR *DeviceAdoptCodeQRArgs,
	clientSession *session.ClientSession,
) (*DeviceAdoptCodeQRResult, error) {
	addUrl := fmt.Sprintf(
		"https://app.bringyour.com/?add=%s",
		url.QueryEscape(adoptCodeQR.AdoptCode),
	)

	pngBytes, err := qrPngBytes(addUrl)
	if err != nil {
		return nil, err
	}

	return &DeviceAdoptCodeQRResult{
		PngBytes: pngBytes,
	}, err
}

type DeviceAdoptStatusArgs struct {
	AdoptCode string `json:"adopt_code"`
	// the secret create-adopt-code returned to the adopting device. The adopt
	// code is shared (QR code, link); the status of an adoption, and the name
	// of the network adopting the device, are only for the device itself.
	AdoptSecret string `json:"adopt_secret"`
}

type DeviceAdoptStatusResult struct {
	Pending               bool                    `json:"pending,omitempty"`
	AssociatedNetworkName string                  `json:"associated_network_name,omitempty"`
	Error                 *DeviceAdoptStatusError `json:"error,omitempty"`
}

type DeviceAdoptStatusError struct {
	Message string `json:"message"`
}

// adoptSecretMatches compares a presented adopt secret with the stored one in
// constant time. An empty secret never matches.
func adoptSecretMatches(presented string, stored string) bool {
	if presented == "" || stored == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(stored)) == 1
}

func DeviceAdoptStatus(
	adoptStatus *DeviceAdoptStatusArgs,
	clientSession *session.ClientSession,
) (adoptStatusResult *DeviceAdoptStatusResult, returnErr error) {
	invalid := &DeviceAdoptStatusResult{
		Error: &DeviceAdoptStatusError{
			Message: "Invalid adopt code.",
		},
	}
	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			clientSession.Ctx,
			`
                SELECT
                    device_adopt.confirmed,
                    network.network_name,
                    device_adopt.adopt_secret
                FROM device_adopt
                LEFT JOIN network ON
                    network.network_id = device_adopt.owner_network_id
                INNER JOIN device_association_code ON
                    device_association_code.device_association_id = device_adopt.device_association_id AND
                    device_association_code.code = $1 AND
                    device_association_code.code_type = $2
            `,
			adoptStatus.AdoptCode,
			CodeTypeAdopt,
		)
		server.WithPgResult(result, err, func() {
			adoptStatusResult = invalid
			if result.Next() {
				var confirmed bool
				var networkName *string
				var adoptSecret string
				server.Raise(result.Scan(
					&confirmed,
					&networkName,
					&adoptSecret,
				))
				// the code alone is shared (QR code, link): without the
				// device's secret the adoption reads as an unknown code
				if !adoptSecretMatches(adoptStatus.AdoptSecret, adoptSecret) {
					return
				}
				adoptStatusResult = &DeviceAdoptStatusResult{
					Pending: !confirmed,
				}
				if networkName != nil {
					adoptStatusResult.AssociatedNetworkName = *networkName
				}
			}
		})
	})

	return
}

type DeviceConfirmAdoptArgs struct {
	AdoptCode             string `json:"adopt_code"`
	AdoptSecret           string `json:"adopt_secret"`
	AssociatedNetworkName string `json:"associated_network_name,omitempty"`
}

type DeviceConfirmAdoptResult struct {
	ByClientJwt string                   `json:"by_client_jwt,omitempty"`
	Error       *DeviceConfirmAdoptError `json:"error,omitempty"`
}

type DeviceConfirmAdoptError struct {
	Message string `json:"message"`
}

func DeviceConfirmAdopt(
	confirmAdopt *DeviceConfirmAdoptArgs,
	clientSession *session.ClientSession,
) (confirmAdoptResult *DeviceConfirmAdoptResult, returnErr error) {
	// a mint refused in the transaction (409 session_limit_reached, ...) is
	// the route's answer, not a 500
	defer recoverSessionRefusal(&confirmAdoptResult, &returnErr)
	// Discover the target network without mutating the adoption record. The
	// entitlement lookup owns separate PostgreSQL/Redis operations and must
	// finish before the adoption transaction checks out its connection.
	var entitlementNetworkId *server.Id
	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			clientSession.Ctx,
			`
				SELECT device_adopt.owner_network_id
				FROM device_association_code
				INNER JOIN device_adopt ON
					device_adopt.device_association_id =
						device_association_code.device_association_id
				INNER JOIN network ON
					network.network_id = device_adopt.owner_network_id
				WHERE
					device_association_code.code = $1 AND
					device_association_code.code_type = $2 AND
					network.network_name = $3 AND
					device_adopt.confirmed = false AND
					device_adopt.adopt_secret = $4 AND
					$5 < device_adopt.expire_time
			`,
			confirmAdopt.AdoptCode,
			CodeTypeAdopt,
			confirmAdopt.AssociatedNetworkName,
			confirmAdopt.AdoptSecret,
			server.NowUtc(),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				entitlementNetworkId = &networkId
			}
		})
	})
	if entitlementNetworkId == nil {
		return &DeviceConfirmAdoptResult{
			Error: &DeviceConfirmAdoptError{Message: "Invalid code."},
		}, nil
	}
	isPro := IsProFresh(clientSession.Ctx, entitlementNetworkId)

	var adopted bool
	deviceId := server.NewId()
	clientId := server.NewId()
	var signedCredential string
	var mintCredential *session.ByJwt
	candidateSessionId := server.NewId()
	mintTime := server.CodecTime(server.NowUtc())
	var networkId server.Id
	var networkName string
	var userId server.Id
	var authType AuthType

	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		server.Raise(session.LockSessionLifecycle(clientSession.Ctx, tx, *entitlementNetworkId, false))
		// the tx callback reruns on commit errors: reset the outcome latch so
		// a rerun that loses the adopt race to a concurrent confirm cannot
		// mint a jwt for the rolled-back device/client of the prior attempt
		adopted = false

		result, err := tx.Query(
			clientSession.Ctx,
			`
                SELECT
                    device_association_id
                FROM device_association_code
                WHERE
                    code = $1 AND
                    code_type = $2
            `,
			confirmAdopt.AdoptCode,
			CodeTypeAdopt,
		)

		var deviceAssociationId *server.Id

		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&deviceAssociationId))
			}
		})

		if deviceAssociationId == nil {
			return
		}

		adoptTime := server.NowUtc()

		tag := server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
                UPDATE device_adopt
                SET
                    confirmed = true,
                    device_id = $6,
                    client_id = $7
                FROM network
                WHERE
                    device_association_id = $1 AND
                    network.network_name = $2 AND
                    device_adopt.owner_network_id = network.network_id AND
                    device_adopt.confirmed = false AND
                    device_adopt.adopt_secret = $4 AND
                    $3 < device_adopt.expire_time AND
					device_adopt.owner_network_id = $5
            `,
			deviceAssociationId,
			confirmAdopt.AssociatedNetworkName,
			adoptTime,
			confirmAdopt.AdoptSecret,
			*entitlementNetworkId,
			// the client this adopts, whose tokens administer nothing
			// (device_adopt_lineage.go)
			deviceId,
			clientId,
		))

		if tag.RowsAffected() == 0 {
			return
		}

		result, err = tx.Query(
			clientSession.Ctx,
			`
                SELECT
                    device_adopt.device_name,
                    device_adopt.device_spec,
                    network.network_id,
                    network.network_name,
										network_user.auth_type as admin_auth_type,
                    device_adopt.owner_user_id
                FROM device_adopt
                INNER JOIN network ON
                    network.network_id = device_adopt.owner_network_id
								LEFT JOIN network_user ON
                    network_user.user_id = network.admin_user_id
                WHERE
                    device_adopt.device_association_id = $1
            `,
			deviceAssociationId,
		)

		var deviceName string
		var deviceSpec string

		server.WithPgResult(result, err, func() {
			result.Next()
			server.Raise(result.Scan(
				&deviceName,
				&deviceSpec,
				&networkId,
				&networkName,
				&authType,
				&userId,
			))
		})

		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
                INSERT INTO device (
                    device_id,
                    network_id,
                    device_name,
                    device_spec,
                    create_time
                )
                VALUES ($1, $2, $3, $4, $5)
            `,
			deviceId,
			networkId,
			deviceName,
			deviceSpec,
			adoptTime,
		))

		if mintCredential == nil {
			mintCredential = session.NewByJwtWithCreateTime(networkId, userId, networkName, mintTime, authType == AuthTypeGuest, isPro).Client(deviceId, clientId)
			if session.SessionCreationEnabled() {
				session.StartSessionMint(mintCredential, candidateSessionId)
			}
		}

		// inserted with the session it is minted on, so the association
		// below writes the row no second time (newClientSessionColumns)
		adoptSessionId, adoptSessionCreateTime := newClientSessionColumns(mintCredential)

		// an adopted device's client is top-level, its own subject (D-ACL-3)
		subjectColumn, subjectValue := NetworkClientAclSubjectInsert("$1")
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
                INSERT INTO network_client (
                    client_id,
                    network_id,
                    device_id,
                    description,
                    create_time,
                    auth_time,
                    session_id,
                    session_create_time`+subjectColumn+`
                )
                VALUES ($1, $2, $3, $4, $5, $5, $6, $7`+subjectValue+`)
            `,
			clientId,
			networkId,
			deviceId,
			deviceName,
			adoptTime,
			adoptSessionId,
			adoptSessionCreateTime,
		))

		server.Raise(session.ValidateByJwtStateInTx(clientSession.Ctx, tx, mintCredential, true))
		server.Raise(session.AssociateSessionClientInTx(clientSession.Ctx, tx, mintCredential, false))
		var mintErr error
		signedCredential, mintErr = session.RegisterAndSignInTx(clientSession.Ctx, tx, mintCredential, "device_adopt", nil, false)
		server.Raise(mintErr)
		adopted = true
	}, server.TxReadCommitted)

	if adopted {
		clientSession.WithByJwt(mintCredential).ObserveAuthenticatedUse()
		confirmAdoptResult = &DeviceConfirmAdoptResult{
			ByClientJwt: signedCredential,
		}
	} else if returnErr == nil {
		confirmAdoptResult = &DeviceConfirmAdoptResult{
			Error: &DeviceConfirmAdoptError{
				Message: "Invalid code.",
			},
		}
		return
	}
	return
}

type DeviceRemoveAdoptCodeArgs struct {
	AdoptCode   string `json:"adopt_code"`
	AdoptSecret string `json:"adopt_secret"`
}

type DeviceRemoveAdoptCodeResult struct {
	Error *DeviceRemoveAdoptCodeError `json:"error,omitempty"`
}

type DeviceRemoveAdoptCodeError struct {
	Message string `json:"message"`
}

func DeviceRemoveAdoptCode(
	removeAdoptCode *DeviceRemoveAdoptCodeArgs,
	clientSession *session.ClientSession,
) (removeAdoptCodeResult *DeviceRemoveAdoptCodeResult, returnErr error) {
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			clientSession.Ctx,
			`
                SELECT
                    device_association_id
                FROM device_association_code
                WHERE
                    code = $1 AND
                    code_type = $2
            `,
			removeAdoptCode.AdoptCode,
			CodeTypeAdopt,
		)

		var deviceAssociationId *server.Id

		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&deviceAssociationId))
			}
		})

		if deviceAssociationId == nil {
			return
		}

		tag := server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
                DELETE FROM device_adopt
                WHERE
                    device_association_id = $1 AND
                    adopt_secret = $2 AND
                    confirmed = false
            `,
			deviceAssociationId,
			removeAdoptCode.AdoptSecret,
		))
		if tag.RowsAffected() == 0 {
			return
		}

		removeAdoptCodeResult = &DeviceRemoveAdoptCodeResult{}
		return
	})

	if removeAdoptCodeResult == nil && returnErr == nil {
		removeAdoptCodeResult = &DeviceRemoveAdoptCodeResult{
			Error: &DeviceRemoveAdoptCodeError{
				Message: "Invalid code.",
			},
		}
		return
	}

	return
}

type DeviceAssociationsResult struct {
	PendingAdoptionDevices []*DeviceAssociation `json:"pending_adoption_devices"`
	IncomingSharedDevices  []*DeviceAssociation `json:"incoming_shared_devices"`
	OutgoingSharedDevices  []*DeviceAssociation `json:"outgoing_shared_devices"`
}

type DeviceAssociation struct {
	Pending         bool    `json:"pending,omitempty"`
	Code            string  `json:"code,omitempty"`
	DeviceName      string  `json:"device_name,omitempty"`
	ClientId        string  `json:"client_id,omitempty"`
	NetworkName     string  `json:"network_name,omitempty"`
	DurationMinutes float64 `json:"duration_minutes,omitempty"`
}

func DeviceAssociations(
	clientSession *session.ClientSession,
) (associationResult *DeviceAssociationsResult, returnErr error) {
	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		pendingAdoptionDevices := []*DeviceAssociation{}
		incomingSharedDevices := []*DeviceAssociation{}
		outgoingSharedDevices := []*DeviceAssociation{}

		checkTime := server.NowUtc()

		// pending adoption
		result, err := conn.Query(
			clientSession.Ctx,
			`
                SELECT

                    device_association_code.code,
                    COALESCE(device_association_name.device_name, device_adopt.device_name) AS device_name,
                    device_adopt.expire_time

                FROM device_adopt
                INNER JOIN device_association_code ON
                    device_association_code.device_association_id = device_adopt.device_association_id
                LEFT JOIN device_association_name ON
                    device_association_name.device_association_id = device_adopt.device_association_id AND
                    device_association_name.network_id = device_adopt.owner_network_id
                WHERE
                    device_adopt.owner_network_id = $1 AND
                    confirmed = false AND
                    $2 < device_adopt.expire_time
            `,
			clientSession.ByJwt.NetworkId,
			checkTime,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var endTime time.Time
				association := &DeviceAssociation{
					Pending: true,
				}
				server.Raise(result.Scan(
					&association.Code,
					&association.DeviceName,
					&endTime,
				))
				association.DurationMinutes = float64(endTime.Sub(checkTime)) / float64(time.Minute)
				pendingAdoptionDevices = append(pendingAdoptionDevices, association)
			}
		})

		// incoming shared
		result, err = conn.Query(
			clientSession.Ctx,
			`
                SELECT

                    device_share.confirmed,
                    device_association_code.code,
                    COALESCE(device_association_name.device_name, device_share.device_name) AS device_name,
                    device_share.client_id,
                    network.network_name

                FROM device_share
                INNER JOIN device_association_code ON
                    device_association_code.device_association_id = device_share.device_association_id
                LEFT JOIN device_association_name ON
                    device_association_name.device_association_id = device_share.device_association_id AND
                    device_association_name.network_id = device_share.guest_network_id
                LEFT JOIN network ON
                    network.network_id = device_share.source_network_id
                WHERE
                    device_share.guest_network_id = $1
            `,
			clientSession.ByJwt.NetworkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var confirmed bool
				var networkName *string
				association := &DeviceAssociation{}
				server.Raise(result.Scan(
					&confirmed,
					&association.Code,
					&association.DeviceName,
					&association.ClientId,
					&networkName,
				))
				association.Pending = !confirmed
				if networkName != nil {
					association.NetworkName = *networkName
				}
				incomingSharedDevices = append(incomingSharedDevices, association)
			}
		})

		// outgoing shared
		result, err = conn.Query(
			clientSession.Ctx,
			`
                SELECT

                    device_share.confirmed,
                    device_association_code.code,
                    COALESCE(device_association_name.device_name, device_share.device_name) AS device_name,
                    device_share.client_id,
                    network.network_name

                FROM device_share
                INNER JOIN device_association_code ON
                    device_association_code.device_association_id = device_share.device_association_id
                LEFT JOIN device_association_name ON
                    device_association_name.device_association_id = device_share.device_association_id AND
                    device_association_name.network_id = device_share.source_network_id
                LEFT JOIN network ON
                    network.network_id = device_share.guest_network_id
                WHERE
                    device_share.source_network_id = $1
            `,
			clientSession.ByJwt.NetworkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var confirmed bool
				var networkName *string
				association := &DeviceAssociation{}
				server.Raise(result.Scan(
					&confirmed,
					&association.Code,
					&association.DeviceName,
					&association.ClientId,
					&networkName,
				))
				association.Pending = !confirmed
				if networkName != nil {
					association.NetworkName = *networkName
				}
				outgoingSharedDevices = append(outgoingSharedDevices, association)
			}
		})

		associationResult = &DeviceAssociationsResult{
			PendingAdoptionDevices: pendingAdoptionDevices,
			IncomingSharedDevices:  incomingSharedDevices,
			OutgoingSharedDevices:  outgoingSharedDevices,
		}
		return
	})

	return
}

type DeviceRemoveAssociationArgs struct {
	Code string `json:"code"`
}

type DeviceRemoveAssociationResult struct {
	Error *DeviceRemoveAssociationError `json:"error,omitempty"`
}

type DeviceRemoveAssociationError struct {
	Message string `json:"message"`
}

func DeviceRemoveAssociation(
	removeAssociation *DeviceRemoveAssociationArgs,
	clientSession *session.ClientSession,
) (removeAssociationResult *DeviceRemoveAssociationResult, returnErr error) {
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			clientSession.Ctx,
			`
                SELECT
                    device_association_id,
                    code_type
                FROM device_association_code
                WHERE
                    code = $1
            `,
			removeAssociation.Code,
		)

		var deviceAssociationId *server.Id
		var codeType CodeType

		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(
					&deviceAssociationId,
					&codeType,
				))
			}
		})

		if deviceAssociationId == nil {
			return
		}

		switch codeType {
		case CodeTypeAdopt:
			// a confirmed adoption keeps its record: it says where the
			// adopted device's client, which stays until it is removed, comes
			// from (device_adopt_lineage.go). Its association is over all the
			// same, so the answer is that it is removed
			var owned bool
			server.Raise(tx.QueryRow(
				clientSession.Ctx,
				`
                    WITH removed AS (
                        DELETE FROM device_adopt
                        WHERE
                            device_association_id = $1 AND
                            owner_network_id = $2 AND
                            confirmed = false
                    )
                    SELECT EXISTS (
                        SELECT 1 FROM device_adopt
                        WHERE
                            device_association_id = $1 AND
                            owner_network_id = $2
                    )
                `,
				deviceAssociationId,
				clientSession.ByJwt.NetworkId,
			).Scan(&owned))
			if !owned {
				return
			}

			removeAssociationResult = &DeviceRemoveAssociationResult{}
			return
		case CodeTypeShare:
			tag := server.RaisePgResult(tx.Exec(
				clientSession.Ctx,
				`
                    DELETE FROM device_share
                    WHERE
                        device_association_id = $1 AND
                        (source_network_id = $2 OR guest_network_id = $2)
                `,
				deviceAssociationId,
				clientSession.ByJwt.NetworkId,
			))
			if tag.RowsAffected() == 0 {
				return
			}

			removeAssociationResult = &DeviceRemoveAssociationResult{}
			return

		default:
			return
		}
	})

	if removeAssociationResult == nil && returnErr == nil {
		removeAssociationResult = &DeviceRemoveAssociationResult{
			Error: &DeviceRemoveAssociationError{
				Message: "Invalid code.",
			},
		}
	}

	return
}

type DeviceSetAssociationNameArgs struct {
	Code       string `json:"code"`
	DeviceName string `json:"device_name"`
}

type DeviceSetAssociationNameResult struct {
	Error *DeviceSetAssociationNameError `json:"error,omitempty"`
}

type DeviceSetAssociationNameError struct {
	Message string `json:"message"`
}

func DeviceSetAssociationName(
	setAssociationName *DeviceSetAssociationNameArgs,
	clientSession *session.ClientSession,
) (setAssociationNameResult *DeviceSetAssociationNameResult, returnErr error) {
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			clientSession.Ctx,
			`
                SELECT
                    device_association_id,
                    code_type
                FROM device_association_code
                WHERE
                    code = $1
            `,
			setAssociationName.Code,
		)

		var deviceAssociationId *server.Id
		var codeType CodeType

		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(
					&deviceAssociationId,
					&codeType,
				))
			}
		})

		if deviceAssociationId == nil {
			return
		}

		switch codeType {
		case CodeTypeAdopt:
			result, err := tx.Query(
				clientSession.Ctx,
				`
                    SELECT
                        owner_network_id
                    FROM device_adopt
                    WHERE
                        device_association_id = $1
                `,
				deviceAssociationId,
			)

			var ownerNetworkId *server.Id

			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&ownerNetworkId))
				}
			})

			if ownerNetworkId != nil && *ownerNetworkId == clientSession.ByJwt.NetworkId {
				server.RaisePgResult(tx.Exec(
					clientSession.Ctx,
					`
                        INSERT INTO device_association_name (
                            device_association_id,
                            network_id,
                            device_name
                        ) VALUES ($1, $2, $3)
                        ON CONFLICT (device_association_id, network_id) DO UPDATE
                        SET
                            device_name = $3
                    `,
					deviceAssociationId,
					clientSession.ByJwt.NetworkId,
					setAssociationName.DeviceName,
				))

				setAssociationNameResult = &DeviceSetAssociationNameResult{}
				return
			} else {
				return
			}

		case CodeTypeShare:
			result, err := tx.Query(
				clientSession.Ctx,
				`
                    SELECT
                        source_network_id,
                        guest_network_id
                    FROM device_share
                    WHERE
                        device_association_id = $1
                `,
				deviceAssociationId,
			)

			var sourceNetworkId *server.Id
			var guestNetworkId *server.Id

			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(
						&sourceNetworkId,
						&guestNetworkId,
					))
				}
			})

			if sourceNetworkId != nil && *sourceNetworkId == clientSession.ByJwt.NetworkId ||
				guestNetworkId != nil && *guestNetworkId == clientSession.ByJwt.NetworkId {
				server.RaisePgResult(tx.Exec(
					clientSession.Ctx,
					`
                        INSERT INTO device_association_name (
                            device_association_id,
                            network_id,
                            device_name
                        ) VALUES ($1, $2, $3)
                        ON CONFLICT (device_association_id, network_id) DO UPDATE
                        SET
                            device_name = $3
                    `,
					deviceAssociationId,
					clientSession.ByJwt.NetworkId,
					setAssociationName.DeviceName,
				))

				setAssociationNameResult = &DeviceSetAssociationNameResult{}
				return
			} else {
				return
			}

		default:
			return
		}
	})

	if setAssociationNameResult == nil && returnErr == nil {
		setAssociationNameResult = &DeviceSetAssociationNameResult{
			Error: &DeviceSetAssociationNameError{
				Message: "Invalid code.",
			},
		}
	}

	return
}

func qrPngBytes(url string) ([]byte, error) {
	q, err := qrcode.New(url, qrcode.Medium)
	if err != nil {
		return nil, err
	}
	q.ForegroundColor = color.RGBA{
		R: 29,
		G: 49,
		B: 80,
		A: 255,
	}
	q.BackgroundColor = color.RGBA{
		R: 255,
		G: 255,
		B: 255,
		A: 255,
	}

	pngBytes, err := q.PNG(256)
	if err != nil {
		return nil, err
	}

	return pngBytes, err
}
