package mailcheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// Signs the Outlook.com test mailbox in, and opens it once to see that it is that one.
func (self *Settings) LoginOutlook(ctx context.Context, out io.Writer) error {
	signIn := newOutlookSignIn(self)
	err := signIn.Login(ctx, out, func(out io.Writer, page string, code string) {
		fmt.Fprintf(out, "Open %s in any browser, type the code %s, and sign in as the Outlook.com test mailbox.\nWaiting for you there ...\n", page, code)
	})
	if err != nil {
		return err
	}
	if _, err := newImapMailboxes(self, signIn).Read(ctx, Outlook, nil); err != nil {
		if errors.Is(err, errMailboxSignIn) {
			return errors.New("signed in, but not to the mailbox in mail_auth_mailboxes.yml, or IMAP is off in it: run mailcheck login outlook again as that mailbox")
		}
		return fmt.Errorf("signed in, but %w", err)
	}
	fmt.Fprintln(out, "Signed in. The daily check reads this mailbox from now on.")
	return nil
}

// A person's first message to each mailbox. `ur` asks at the terminal, and their yes approves the mailbox for the test
// network's address, so the daily message goes with nobody present.
func (self *Settings) Approve(out io.Writer) error {
	for _, provider := range Providers() {
		fmt.Fprintf(out, "\n%s:\n", ProviderName(provider))
		input, err := textInput("This message approves this mailbox for URnetwork's daily delivery test. Nobody needs to answer it.\n")
		if err != nil {
			return err
		}
		err = self.RunUr(input, "mail", "send", "--from="+self.Address, "--to="+self.Mailboxes[provider].Address, "--subject=URnetwork's delivery test begins")
		input.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// A file that reads as text and then ends. text is far below what a pipe holds.
func textInput(text string) (*os.File, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer writer.Close()
	if _, err := writer.WriteString(text); err != nil {
		reader.Close()
		return nil, err
	}
	return reader, nil
}

// What is set and what is missing, with no address and no secret, and nobody asked. off and err are Load's.
func (self *Settings) WriteStatus(out io.Writer, off string, err error) error {
	switch {
	case off != "":
		fmt.Fprintln(out, "The daily check is off:", off)
		return nil
	case err != nil:
		fmt.Fprintln(out, "The daily check can't run:", err)
		return nil
	}
	fmt.Fprintf(out, "Set up for %d sending addresses at Gmail, Outlook.com and Yahoo: %d messages a day.\n",
		len(self.Bridge.Dns.SendingAddresses), len(self.Bridge.Dns.SendingAddresses)*len(Providers()))
	fmt.Fprintln(out, "They come from the test network's ordinary address. Mail from a category's address isn't in this check: send one by hand.")
	if newOutlookSignIn(self).SignedIn() {
		fmt.Fprintln(out, "Outlook.com: signed in.")
	} else {
		fmt.Fprintln(out, "Outlook.com: not signed in. Run mailcheck login outlook.")
	}
	journal, err := OpenJournal(self.StateFolder)
	if errors.Is(err, errJournalHeld) {
		fmt.Fprintln(out, "mailcheck is running.")
		return nil
	}
	if err != nil {
		return err
	}
	journal.Close()
	fmt.Fprintln(out, "mailcheck isn't running.")
	return nil
}
