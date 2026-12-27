// server/cli/mailcheck (DESIGN §15.9.1's canary; QD-2238): the operator's side of the daily check that Gmail,
// Outlook.com and Yahoo take and authenticate URnetwork's mail (package mailcheck). It runs beside the site's monitor,
// as the same user, on the settings both read: config's mail_auth.yml and the vault's mail_auth_mailboxes.yml. The
// check covers mail from the test network's ordinary address, not from a category's.
//
//	mailcheck                 serves the monitor until it's stopped
//	mailcheck status          what is set and what is missing, asking nobody
//	mailcheck login outlook   signs the Outlook.com test mailbox in once, with a code on Microsoft's page
//	mailcheck approve         a person approves the three mailboxes once, by a first message to each
//	mailcheck ur <args>       `ur` as the test network's, such as mailcheck ur login
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/mailcheck"
)

const usage = "usage: mailcheck [status | login outlook | approve | ur <args>]"

func main() {
	// a person's own command at their terminal, which `ur` takes over: it ends here, and nothing ships its output
	runAtTerminal(os.Args[1:])
	logs := server.ScrubCommandLogs()
	defer logs.Flush()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	defer stop()
	settings, off, err := mailcheck.Load()
	if err == nil && off == "" {
		glog.Infof("[mailcheck]serves the monitor's daily check of mail from the test network's ordinary address; mail from a category's address isn't in it\n")
		err = mailcheck.Serve(ctx, settings)
	}
	if off != "" {
		glog.Errorf("[mailcheck]off: %s\n", off)
		logs.Exit(1)
	}
	if err != nil {
		glog.Errorf("[mailcheck]%s\n", err)
		logs.Exit(1)
	}
}

// Runs args, a person's command, and ends the process. It returns for none, the service.
func runAtTerminal(args []string) {
	if len(args) == 0 {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	err := run(ctx, args, os.Stdout)
	var exit *exec.ExitError
	switch {
	case err == nil:
		os.Exit(0)
	case errors.As(err, &exit):
		// `ur` said why itself
		os.Exit(max(exit.ExitCode(), 1))
	}
	fmt.Fprintln(os.Stderr, "mailcheck:", err)
	os.Exit(1)
}

func run(ctx context.Context, args []string, out io.Writer) error {
	command := args[0]
	switch {
	case command == "ur" && 1 < len(args):
	case (command == "status" || command == "approve") && len(args) == 1:
	case command == "login" && len(args) == 2 && args[1] == mailcheck.Outlook:
	default:
		return errors.New(usage)
	}
	settings, off, err := mailcheck.Load()
	if settings == nil {
		if err == nil {
			err = errors.New("off: " + off)
		}
		return err
	}
	if command == "status" {
		return settings.WriteStatus(out, off, err)
	}
	if command == "ur" {
		// the test network's own account and address come first, before there are mailboxes
		return settings.RunUr(nil, args[1:]...)
	}
	if off != "" {
		return errors.New("off: " + off)
	}
	if err != nil {
		return err
	}
	if command == "approve" {
		return settings.Approve(out)
	}
	return settings.LoginOutlook(ctx, out)
}
