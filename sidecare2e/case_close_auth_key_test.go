//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The auth keys api keeps (INTEGRATION.md 10.3's check 1; README.md, "The shared close"). `ur login` mints a single-use
// auth key by a one-command admin token, and api keeps the answer of that token's use for two hours, so that a retry
// gets the same key (DESIGN §7.8): the key stands in the clear in admin_token_use.result and in no other place. The
// scan passes it there alone, and only a key that admits nobody by now: its uses are spent or its time is over.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// One of api's auth keys as its row holds it, which has the secret's digest and never the secret.
type caseAuthKey struct {
	secretSha256 []byte
	expireTime   time.Time
	maxUses      int
	useCount     int
}

// Keys of the case that still admit a device at its end, and why that is right.
type caseUnspentAuthKeys struct {
	most   int
	reason string
	// The keys are gone with the member who made them, and admit nobody.
	removed bool
}

// Lets up to most of the answers api keeps name a key it no longer has, for the reason given: a member's removal deletes
// the keys the member made, and the answers that hold them stay until their own time. A case that says nothing has none.
func (self *caseClose) expectRemovedAuthKeys(most int, reason string) error {
	if most < 1 || reason == "" {
		return fmt.Errorf("a case removes some auth keys for a reason: %d, %q", most, reason)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.unspentAuthKeys = append(self.unspentAuthKeys, &caseUnspentAuthKeys{most: most, reason: reason, removed: true})
	return nil
}

// Lets up to most of the keys api keeps still admit a device at the case's end, for the reason given: a sign-in that
// was refused has used none, so its key stands for the five minutes it has. A case that says nothing is held to none.
func (self *caseClose) expectUnspentAuthKeys(most int, reason string) error {
	if most < 1 || reason == "" {
		return fmt.Errorf("a case leaves some auth keys unspent for a reason: %d, %q", most, reason)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.unspentAuthKeys = append(self.unspentAuthKeys, &caseUnspentAuthKeys{most: most, reason: reason})
	return nil
}

// Every answer of an admin command that api keeps, then every auth key. The answers come first: the key an answer holds
// was written in the answer's own transaction, so a sign-in that runs on meanwhile adds none without its row.
func caseKeptAnswers(ctx context.Context) (answers [][]byte, keys map[server.Id]*caseAuthKey, returnErr error) {
	keys = map[server.Id]*caseAuthKey{}
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT result FROM admin_token_use WHERE result IS NOT NULL ORDER BY use_time, jti`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var answer []byte
					server.Raise(result.Scan(&answer))
					answers = append(answers, answer)
				}
			})
			result, err = conn.Query(ctx, `SELECT auth_key_id, secret_sha256, expire_time, max_uses, use_count FROM network_auth_key`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var keyId server.Id
					key := &caseAuthKey{}
					server.Raise(result.Scan(&keyId, &key.secretSha256, &key.expireTime, &key.maxUses, &key.useCount))
					keys[keyId] = key
				}
			})
		})
	}, func(err error) {
		returnErr = err
	})
	return answers, keys, returnErr
}

// How many of the answers api keeps hold an auth key.
func caseKeptAuthKeyCount(ctx context.Context) (int, error) {
	answers, _, err := caseKeptAnswers(ctx)
	keptCount := 0
	for _, body := range answers {
		answer := &model.CreateAuthKeyResult{}
		if err := json.Unmarshal(body, answer); err == nil && answer.AuthKey != "" {
			keptCount += 1
		}
	}
	return keptCount, err
}

// Which of api's keys an answer's bearer is, or why it is none. The reason names the key's id alone.
func caseAnsweredAuthKey(answer *model.CreateAuthKeyResult, keys map[server.Id]*caseAuthKey) (key *caseAuthKey, keyId server.Id, whyNone string) {
	if answer.AuthKeyId == nil {
		return nil, keyId, "an answer holds an auth key and names none"
	}
	keyId = *answer.AuthKeyId
	bearerId, secret, err := model.ParseAuthKeyBearer(answer.AuthKey)
	if err != nil {
		return nil, keyId, fmt.Sprintf("the answer that names auth key %s holds none: %v", keyId, err)
	}
	key, known := keys[keyId]
	if !known {
		return nil, keyId, fmt.Sprintf("an answer holds auth key %s, which is none of api's", keyId)
	}
	if secretSha256 := sha256.Sum256(secret); bearerId != keyId || !bytes.Equal(secretSha256[:], key.secretSha256) {
		return nil, keyId, fmt.Sprintf("the answer that names auth key %s holds another key's bearer", keyId)
	}
	return key, keyId, ""
}

// Whether the key an answer names is the one its bearer spells, so that only its row can be missing.
func caseAnswerHoldsItsOwnKey(answer *model.CreateAuthKeyResult) bool {
	bearerId, _, err := model.ParseAuthKeyBearer(answer.AuthKey)
	return err == nil && answer.AuthKeyId != nil && bearerId == *answer.AuthKeyId
}

// Lets capture's scan pass the keys that stand where api keeps its answers, which readCaseAuthKeys then judges.
func expectCaseAuthKeys(capture *sidecartest.PrivacyCapture) error {
	return errors.Join(
		capture.ExpectCredential("auth_key", sidecartest.PrivacyClassPostgres, "postgres admin_token_use"),
		capture.ExpectCredential("enclave_auth_key", sidecartest.PrivacyClassPostgres, "postgres admin_token_use"),
	)
}

// Holds a case that runs no shared close, and scans its world itself, to the rule: call it before the scan. A case with
// one is held to it as it closes.
func requireCaseAuthKeys(ctx context.Context, t testing.TB, capture *sidecartest.PrivacyCapture) {
	t.Helper()
	if closing := caseCloseRunning.Load(); closing != nil && closing.currentCapture() == capture {
		return
	}
	if err := expectCaseAuthKeys(capture); err != nil {
		t.Fatal(err)
	}
	reading, err := readCaseAuthKeys(ctx, capture, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range reading.Findings() {
		t.Errorf("privacy: %s", finding)
	}
}

// What the ledger holds of the auth keys that the case made and nobody spent.
func (self *caseClose) readKeptAuthKeys(ctx context.Context) (*sidecartest.CaseReading, error) {
	unspent := func() []*caseUnspentAuthKeys {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return append([]*caseUnspentAuthKeys{}, self.unspentAuthKeys...)
	}()
	return readCaseAuthKeys(ctx, self.currentCapture(), unspent)
}

// Holds the keys in the answers api keeps to those that admit nobody, but for as many as unspent says, and scans the
// rest of each answer as every other row is: what a key's own field holds is judged here, and the same key in any other
// field is a finding.
func readCaseAuthKeys(ctx context.Context, capture *sidecartest.PrivacyCapture, unspent []*caseUnspentAuthKeys) (*sidecartest.CaseReading, error) {
	answers, keys, err := caseKeptAnswers(ctx)
	if err != nil {
		return nil, fmt.Errorf("the answers of admin commands: %w", err)
	}
	reading := sidecartest.NewCaseReading()
	// a case in which nobody signed in by a command keeps no answer, which is no fault: both tables were read
	reading.Looked("tables of auth keys and answers", 2)
	// what api judges a key's life by, in every world
	now := server.NowUtc()
	keptCount, live, gone := 0, []string{}, []string{}
	rests := []*sidecartest.PrivacyItem{}
	for index, body := range answers {
		answer := &model.CreateAuthKeyResult{}
		// another command's answer has other fields, and one that does not read as JSON has no key's own field
		if err := json.Unmarshal(body, answer); err == nil && answer.AuthKey != "" {
			keptCount += 1
			key, keyId, whyNone := caseAnsweredAuthKey(answer, keys)
			if _, known := keys[keyId]; !known && caseAnswerHoldsItsOwnKey(answer) {
				gone = append(gone, whyNone)
			} else if whyNone != "" {
				reading.Findf("%s", whyNone)
			} else if key.useCount < key.maxUses && now.Before(key.expireTime) {
				live = append(live, fmt.Sprintf("auth key %s, in an answer api keeps, still admits a device until %s: %d of its %d uses are spent",
					keyId, key.expireTime.Format(time.RFC3339), key.useCount, key.maxUses))
			}
			field, err := json.Marshal(answer.AuthKey)
			if err != nil {
				return nil, err
			}
			body = bytes.Replace(body, field, []byte(`""`), 1)
		}
		rests = append(rests, &sidecartest.PrivacyItem{
			Class: sidecartest.PrivacyClassPostgres, Name: fmt.Sprintf("the rest of answer %d api keeps", index+1), Body: body,
		})
	}
	most, mostGone, reasons := 0, 0, []string{}
	for _, each := range unspent {
		if each.removed {
			mostGone += each.most
			reasons = append(reasons, fmt.Sprintf("%d removed: %s", each.most, each.reason))
			continue
		}
		most += each.most
		reasons = append(reasons, fmt.Sprintf("%d: %s", each.most, each.reason))
	}
	if most < len(live) {
		for _, line := range live {
			reading.Findf("%s", line)
		}
	}
	if mostGone < len(gone) {
		for _, line := range gone {
			reading.Findf("%s", line)
		}
	}
	for _, finding := range capture.FindIn(rests) {
		reading.Findf("%s", finding)
	}
	if 0 < keptCount {
		reading.Note("auth keys in answers api keeps", fmt.Sprintf("%d, %d of which still admit a device", keptCount, len(live)))
	}
	if 0 < len(reasons) {
		reading.Note("auth keys the case leaves unspent or removes, at most", strings.Join(reasons, "\n"))
	}
	return reading, nil
}

// Writes one auth key as api does, and the answer api keeps of the command that made it, for the close's own test. The
// bearer is one the scan looks for. change edits the answer, or the key's row by its id, before they are written.
func plantCaseAuthKey(ctx context.Context, t testing.TB, capture *sidecartest.PrivacyCapture, networkId server.Id, useCount int, lifetime time.Duration, change func(answer map[string]any)) (keyId server.Id, bearer string) {
	t.Helper()
	keyId, secret := server.NewId(), sha256.Sum256(server.NewId().Bytes())
	encoding := base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
	bearer = "ur-authkey-" + encoding.EncodeToString(keyId.Bytes()) + "-" + encoding.EncodeToString(secret[:])
	capture.AddSecret("auth_key", []byte(bearer))
	answer := map[string]any{"auth_key_id": keyId, "auth_key": bearer}
	if change != nil {
		change(answer)
	}
	body, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	now, secretSha256 := server.NowUtc(), sha256.Sum256(secret[:])
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_auth_key (auth_key_id, network_id, secret_sha256, creator_user_id, create_time, expire_time, max_uses, use_count)
			VALUES ($1, $2, $3, $4, $5, $6, 1, $7)
		`, keyId, networkId, secretSha256[:], server.NewId(), now.Add(-time.Hour), now.Add(lifetime), useCount))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO admin_token_use (jti, member_id, cmd, result, use_time) VALUES ($1, $2, 'case-planted', $3, $4)
		`, server.NewId().String(), server.NewId(), body, now))
	})
	return keyId, bearer
}

// One key of each kind the rule judges, in the answers api keeps, and what the close must say of it. The two that admit
// nobody pass, so an answer the rule refused by mistake is a finding that nobody planted.
func plantCaseAuthKeys(ctx context.Context, t testing.TB, capture *sidecartest.PrivacyCapture, networkId server.Id) (says []string) {
	t.Helper()
	_, spent := plantCaseAuthKey(ctx, t, capture, networkId, 1, time.Hour, nil)
	plantCaseAuthKey(ctx, t, capture, networkId, 0, -time.Minute, nil)
	live, _ := plantCaseAuthKey(ctx, t, capture, networkId, 0, time.Hour, nil)
	unknown := server.NewId()
	plantCaseAuthKey(ctx, t, capture, networkId, 1, time.Hour, func(answer map[string]any) { answer["auth_key_id"] = unknown })
	plantCaseAuthKey(ctx, t, capture, networkId, 1, time.Hour, func(answer map[string]any) { delete(answer, "auth_key_id") })
	swapped, _ := plantCaseAuthKey(ctx, t, capture, networkId, 1, time.Hour, func(answer map[string]any) { answer["auth_key"] = spent })
	// a spent key again in a field that is not its own, and in another store
	plantCaseAuthKey(ctx, t, capture, networkId, 1, time.Hour, func(answer map[string]any) { answer["note"] = spent })
	server.Redis(ctx, func(client server.RedisClient) {
		server.Raise(client.Set(ctx, "case_planted:auth_key", spent, time.Hour).Err())
	})
	return []string{
		fmt.Sprintf("auth key %s, in an answer api keeps, still admits a device", live),
		fmt.Sprintf("an answer holds auth key %s, which is none of api's", unknown),
		"an answer holds an auth key and names none",
		fmt.Sprintf("the answer that names auth key %s holds another key's bearer", swapped),
		"secret auth_key in CC3/postgres the rest of answer ",
		"secret auth_key in CC3/redis redis case_planted:auth_key",
	}
}

// The rule holds a case with no shared close too: an answer of each kind it refuses is named, and one of each kind it
// passes is not, by the rule or by the scan that follows it.
func TestE2eCaseAuthKeysAreHeldWithNoSharedClose(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := NewWorld(t, func() *WorldSettings {
			settings := DefaultWorldSettings()
			settings.NetworkCount = 0
			return settings
		}())
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), time.Minute)
		defer cancel()
		capture := world.T3().Net().Capture()
		if err := expectCaseServiceKeys(capture); err != nil {
			t.Fatal(err)
		}
		if _, err := sidecart3.CaptureStores(world.T3().Net(), nil); err != nil {
			t.Fatal(err)
		}
		// a spent key and one whose time is over
		plantCaseAuthKey(ctx, t, capture, server.NewId(), 1, time.Hour, nil)
		plantCaseAuthKey(ctx, t, capture, server.NewId(), 0, -time.Minute, nil)
		requireCaseAuthKeys(ctx, t, capture)
		if findings := capture.Scan(); len(findings) != 0 {
			t.Errorf("keys that admit nobody, where api keeps its answers: %v", findings)
		}
		// a key that went with the member who made it is named, unless the case says that it removes one
		removed, _ := plantCaseAuthKey(ctx, t, capture, server.NewId(), 1, time.Hour, nil)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_auth_key WHERE auth_key_id = $1`, removed))
		})
		removes := []*caseUnspentAuthKeys{{most: 1, reason: "the case removes a member", removed: true}}
		if reading, err := readCaseAuthKeys(ctx, capture, removes); err != nil || len(reading.Findings()) != 0 {
			t.Errorf("the key of a member the case removes: %v, %v", reading, err)
		}
		says := append(plantCaseAuthKeys(ctx, t, capture, server.NewId()), fmt.Sprintf("an answer holds auth key %s, which is none of api's", removed))
		reading, err := readCaseAuthKeys(ctx, capture, nil)
		if err != nil {
			t.Fatal(err)
		}
		// what a case removes excuses no answer that names another key than the one it holds
		excused, err := readCaseAuthKeys(ctx, capture, removes)
		if err != nil {
			t.Fatal(err)
		}
		if len(excused.Findings()) != len(reading.Findings())-1 {
			t.Errorf("one removed key excuses more than itself: %q of %q", excused.Findings(), reading.Findings())
		}
		found := reading.Findings()
		for _, finding := range capture.Scan() {
			found = append(found, finding.String())
		}
		for _, want := range says {
			if !slices.ContainsFunc(found, func(finding string) bool { return strings.Contains(finding, want) }) {
				t.Errorf("nothing says %q of %q", want, found)
			}
		}
		for _, finding := range found {
			if !slices.ContainsFunc(says, func(want string) bool { return strings.Contains(finding, want) }) {
				t.Errorf("a finding that nobody planted: %s", finding)
			}
		}
	})
}
