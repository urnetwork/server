package main

// `bringyourctl acquisition report`: sign-ups per channel and utm_* values,
// and how many of them have Pro, paid or not (model
// network_acquisition_report.go). Counts only; the process is read only.

import (
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func acquisitionReportCommand(opts docopt.Opts, stdout io.Writer) int {
	campaign, _ := opts.String("--campaign")
	server.RequirePgReadOnly()
	rows := model.NetworkAcquisitionReport(context.Background(), strings.ToLower(strings.TrimSpace(campaign)))
	fmt.Fprint(stdout, acquisitionReportText(rows, campaign))
	return 0
}

func acquisitionReportText(rows []*model.NetworkAcquisitionReportRow, campaign string) string {
	b := &strings.Builder{}
	scope := "every campaign"
	if campaign != "" {
		scope = fmt.Sprintf("utm_campaign %q", strings.ToLower(strings.TrimSpace(campaign)))
	}
	signups, paid, proUnpaid := 0, 0, 0
	for _, row := range rows {
		signups += row.Signups
		paid += row.Paid
		proUnpaid += row.ProUnpaid
	}
	fmt.Fprintf(b, "acquisition report, %s: %d sign-ups, %d paid Pro, %d Pro not yet paid (trial or free window)\n", scope, signups, paid, proUnpaid)
	if len(rows) == 0 {
		return b.String()
	}
	w := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "campaign\tchannel\tsource\tmedium\tcontent\tsign-ups\tpaid\tpro-unpaid\tfirst\tlatest")
	for _, row := range rows {
		fmt.Fprintf(
			w,
			"%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\n",
			acquisitionReportValue(row.UtmCampaign),
			acquisitionReportValue(row.Channel),
			acquisitionReportValue(row.UtmSource),
			acquisitionReportValue(row.UtmMedium),
			acquisitionReportValue(row.UtmContent),
			row.Signups,
			row.Paid,
			row.ProUnpaid,
			row.FirstTime.UTC().Format(time.DateOnly),
			row.LatestTime.UTC().Format(time.DateOnly),
		)
	}
	w.Flush()
	return b.String()
}

func acquisitionReportValue(value string) string {
	if value == "" {
		return "-"
	}
	return value
}
