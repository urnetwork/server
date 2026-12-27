// `bringyourctl services remove-requests` removes what one mail address sent
// through the Services form, from both of its tables, when the person asks
// (model.RemoveServicesRequestsByEmail; owner decision 1140, 2026-12-23: the
// form's requests otherwise go after 12 months by themselves).
//
// Without --commit it is a dry run in a read-only process, so PostgreSQL refuses
// any write on its path. No digest binds the two: a request that arrives between
// them is one the person wants gone too.
//
// It prints each request's kind and times, never the address or anything the
// person typed. The sales Slack channel has its own copy of each request, which
// this can't delete, so it says when each was posted there.
package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func servicesRemoveRequestsCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	email, _ := opts.String("--email")
	commit, _ := opts.Bool("--commit")
	if !commit {
		server.RequirePgReadOnly()
	}
	return runServicesRemoveRequests(context.Background(), stdout, stderr, email, commit)
}

// Returns the exit code: 0 for a dry run or a removal, also of nothing, and 2 for
// an address that isn't one.
func runServicesRemoveRequests(ctx context.Context, stdout io.Writer, stderr io.Writer, email string, commit bool) int {
	var requests []*model.ServicesRequest
	var err error
	if commit {
		requests, err = model.RemoveServicesRequestsByEmail(ctx, email)
	} else {
		requests, err = model.GetServicesRequestsByEmail(ctx, email)
	}
	if err != nil {
		fmt.Fprintf(stderr, "services remove-requests: --email: %s\n", err)
		return 2
	}
	fmt.Fprint(stdout, servicesRequestsText(requests, commit))
	return 0
}

func servicesRequestsText(requests []*model.ServicesRequest, commit bool) string {
	text := fmt.Sprintf("services remove-requests DRY RUN: nothing was changed. Requests of this address: %d\n", len(requests))
	if commit {
		text = fmt.Sprintf("services remove-requests: removed %d request(s) of this address\n", len(requests))
	}
	posted := false
	for _, request := range requests {
		slack := "not posted to Slack"
		if request.NotifyTime != nil {
			posted = true
			slack = fmt.Sprintf("posted to Slack %s", request.NotifyTime.UTC().Format(time.RFC3339))
		}
		text += fmt.Sprintf("  %s sent %s, %s\n", request.InquiryType, request.CreateTime.UTC().Format(time.RFC3339), slack)
	}
	if posted {
		text += "The sales Slack channel keeps its own copy. Delete those messages there by hand.\n"
	}
	if !commit && 0 < len(requests) {
		text += "To remove them, run the same command with --commit.\n"
	}
	return text
}
