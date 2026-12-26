// Artifact staging permission is only the authenticated API account's bounded
// storage budget. Historical VPK/hotkey and complete replay remain independent.
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// The server chooses the deployment; no request may select quota namespaces,
// another operator's credentials, storage paths or a validator identity.
func StReserveAttemptUpload(ctx context.Context, accountId server.Id, size uint64) error {
	return stReserveAttemptUpload(ctx, accountId, size, func(cfg *StConfig) error {
		return model.ReserveStAttemptUpload(ctx, cfg.DeploymentKey(), accountId, size, cfg.AttemptUploadBudget)
	})
}

// StReserveClientKeyObservations charges a batch's largest response for each of
// its members, before any database, chain, signing or publication work, or
// refuses the batch and charges nothing. A member's charge covers the
// reservation attempts the protocol gives one exact request, nonce included:
// the reader sends a failed batch again once, or a batch whose work was refused
// in smaller parts, and each member is still charged once. No failure gives a
// charge back, so the hour's budget bounds the work as before.
func StReserveClientKeyObservations(ctx context.Context, accountId server.Id, requests []protocol.ClientKeyObservationRequest) error {
	if len(requests) == 0 {
		return errors.New("503 Attempt upload quota owner is invalid.")
	}
	return stReserveAttemptUpload(ctx, accountId, protocol.MaxClientKeyHistoryResponseBytes, func(cfg *StConfig) error {
		members := make([][sha256.Size]byte, len(requests))
		for index, request := range requests {
			encoded, err := json.Marshal(request)
			if err != nil {
				return err
			}
			members[index] = sha256.Sum256(encoded)
		}
		return model.ReserveStAttemptUploadMembers(ctx, cfg.DeploymentKey(), accountId, members, protocol.MaxClientKeyObservationReservationAttempts, protocol.MaxClientKeyHistoryResponseBytes, cfg.AttemptUploadBudget)
	})
}

func stReserveAttemptUpload(ctx context.Context, accountId server.Id, size uint64, reserve func(cfg *StConfig) error) error {
	if ctx == nil || accountId == (server.Id{}) || size == 0 {
		return errors.New("503 Attempt upload quota owner is invalid.")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg := stConfig()
	if cfg == nil || !cfg.Enabled || cfg.DeploymentKey() == "" || cfg.AttemptUploadBudget.Validate() != nil {
		return errors.New("503 Attempt upload is not configured.")
	}
	if err := reserve(cfg); err != nil {
		var rateLimit interface{ RetryAfterSeconds() int }
		if errors.As(err, &rateLimit) {
			return err
		}
		return router.PrivateCause(http.StatusServiceUnavailable, "Attempt upload quota unavailable.", err)
	}
	return nil
}
