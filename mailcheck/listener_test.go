package mailcheck

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// Only a socket that nobody listens on is replaced.
func TestLeftoverSocket(t *testing.T) {
	_, settings := newTestMail(t)
	path := settings.Bridge.MailAuth.Socket
	left, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := listenPrivate(path); err != errSocketTaken {
		t.Fatalf("a socket in use: %v", err)
	}
	// as a run that was killed leaves it
	left.SetUnlinkOnClose(false)
	left.Close()
	listener, err := listenPrivate(path)
	if err != nil {
		t.Fatalf("a leftover socket: %v", err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the socket's rights: %v, %v", info, err)
	}
	listener.Close()

	if err := os.WriteFile(path, []byte("a person's file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenPrivate(path); err != errSocketTaken {
		t.Errorf("a file at the socket's place: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "a person's file" {
		t.Errorf("the file at the socket's place: %q, %v", data, err)
	}
	open := filepath.Join(filepath.Dir(path), "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := listenPrivate(filepath.Join(open, "s")); err != errPrivate {
		t.Errorf("a folder that others read: %v", err)
	}
	if _, err := OpenJournal(open); err != errPrivate {
		t.Errorf("a journal in a folder that others read: %v", err)
	}
}

// A journal that doesn't read stops the program before it sends anything twice.
func TestBrokenJournal(t *testing.T) {
	_, settings := newTestMail(t)
	if err := os.Mkdir(settings.StateFolder, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"{", `{"a":null}`, `[]`} {
		if err := os.WriteFile(filepath.Join(settings.StateFolder, "journal.json"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if journal, err := OpenJournal(settings.StateFolder); err != errJournalRead {
			t.Errorf("%q: %v, %v", text, journal, err)
		}
	}
}
