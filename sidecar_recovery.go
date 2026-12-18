// Recovery admission (QD-2003, QD-2005). A global hold can be lifted
// before the incident has resolved a restored class of data. The primary's
// database comment survives process restarts and binds both checks to the
// same incident as the authorized recovery steps in sidecarrestore.
package server

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

var sidecarRecoveryMarker = regexp.MustCompile(`^sidecar-restore incident=([A-Za-z0-9._-]+)(?: quarantine=(compute,feedback|compute|feedback|none))?$`)

// Return the exact incident and its unresolved classes. A bare legacy
// marker establishes provenance only. A malformed marker grants nothing.
func parseSidecarRecoveryMarker(comment string) (string, string) {
	fields := sidecarRecoveryMarker.FindStringSubmatch(comment)
	if fields == nil {
		if strings.Contains(strings.ToLower(comment), "sidecar-restore") {
			return "", "compute,feedback"
		}
		return "", "none"
	}
	if fields[2] == "" {
		return fields[1], "compute,feedback"
	}
	return fields[1], fields[2]
}

// The exact incident, if the whole primary comment is a recognized marker.
// Authorized recovery steps require this identity even during quarantine.
func SidecarRestoreIncident(comment string) string {
	incident, _ := parseSidecarRecoveryMarker(comment)
	return incident
}

// Read only from the current primary, on every admission. An absent comment
// on an ordinary database is a successful empty answer, unlike a failed read.
func SidecarRestoreComment(ctx context.Context) (string, error) {
	var comment string
	var read bool
	if r := HandleError(func() {
		Db(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(ctx, `
                SELECT coalesce(pg_catalog.shobj_description(d.oid, 'pg_database'), '')
                FROM pg_catalog.pg_database AS d
                WHERE d.datname = current_database()
            `).Scan(&comment))
			read = true
		}, OptNoRetry(), OptReadOnly())
	}); r != nil || !read {
		return "", fmt.Errorf("the restore marker could not be read: %v", r)
	}
	return comment, nil
}

// Check before admitting an ordinary compute or feedback request or worker
// unit. Never use this for health checks, open streams or recovery steps.
func SidecarRecoveryHeld(ctx context.Context, service string) bool {
	return sidecarRecoveryHeld(ctx, service, CurrentSidecarConfig(), SidecarRestoreComment)
}

// The host's current accepted config takes precedence. A failed first read
// gives no authority. A bad refresh preserves the reader's last accepted value.
func sidecarRecoveryHeld(ctx context.Context, service string, config *SidecarConfig, read func(context.Context) (string, error)) bool {
	if (service != "compute" && service != "feedback") || config == nil || config.FailedFirstRead() || config.RestoreHold() || read == nil || ctx.Err() != nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, PgPingTimeout)
	defer cancel()
	comment, err := read(ctx)
	if err != nil || ctx.Err() != nil {
		return true
	}
	_, quarantine := parseSidecarRecoveryMarker(comment)
	return quarantine == "compute,feedback" || quarantine == service
}
