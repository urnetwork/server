package controller

// Provider idempotency keys for the objects a money route makes at Stripe and
// Circle. A keyed request to a route that takes idempotency keys
// (router/idempotency.go) runs once and answers its repeats from its record,
// but its handler can run again under the same key: after it answered a
// server error or panicked once it had made its objects (its claim is given
// back), or when its record was lost. Each object it makes then carries a key
// derived from the request's (router.IdempotencyProviderKey), the same in
// every run, and the provider answers the run again with the object the first
// run made instead of making a second one. Stripe and Circle keep a key for
// at least a day, as long as the record (router.DefaultDurableIdempotencySettings).

import (
	"context"
	"crypto/sha256"

	"github.com/google/uuid"

	"github.com/urnetwork/server/v2026/router"
)

// The provider idempotency key of one object a keyed request makes: the
// request's provider key and the object's name, so that every object one
// request makes has a key of its own (Stripe refuses one key for a request
// with other parameters). "" for a request without a key, which makes new
// objects as before keys.
func providerIdempotencyKey(ctx context.Context, object string) string {
	key, ok := router.IdempotencyProviderKey(ctx)
	if !ok {
		return ""
	}
	return key + "-" + object
}

// providerIdempotencyKey in the form of a version 4 UUID, for a provider that
// takes nothing else (Circle's idempotencyKey). "" for a request without a
// key.
func providerIdempotencyUuid(ctx context.Context, object string) string {
	key := providerIdempotencyKey(ctx, object)
	if key == "" {
		return ""
	}
	digest := sha256.Sum256([]byte("urnetwork provider idempotency uuid v1:" + key))
	digest[6] = (digest[6] & 0x0f) | 0x40
	digest[8] = (digest[8] & 0x3f) | 0x80
	return uuid.UUID(digest[:16]).String()
}

// What a Stripe create's params take an idempotency key with (stripe.Params).
type stripeIdempotentParams interface {
	SetIdempotencyKey(key string)
}

// Sets a Stripe create's idempotency key for the object (providerIdempotencyKey);
// nothing for a request without a key.
func stripeSetIdempotencyKey(ctx context.Context, params stripeIdempotentParams, object string) {
	if key := providerIdempotencyKey(ctx, object); key != "" {
		params.SetIdempotencyKey(key)
	}
}
