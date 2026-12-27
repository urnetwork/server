package mailcheck

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/server/monitor"
)

// The states of one delivery in the journal. A delivery is sent at most once: only one with no entry, or one that an
// answer proved unsent, is ever sent.
const (
	// Written before `ur` is asked. Found at a start, nobody knows whether the mail went: it becomes uncertain.
	stateSending = "sending"
	// Asked, and nothing went: a person has to approve the mailbox first, or `ur` can't send now. The same mail is asked
	// for again.
	stateWaiting = "waiting"
	// Queued by the test network under Entry.MessageId.
	stateSent = "sent"
	// Refused for good, or gone nobody knows whether: failed for the day, never asked for again.
	stateRefused   = "refused"
	stateUncertain = "uncertain"
)

// One delivery.
type Entry struct {
	State string    `json:"state"`
	Time  time.Time `json:"time"`
	// Without its brackets.
	MessageId string `json:"message_id,omitempty"`
	// smtpedge was told this message's sending address.
	Named bool `json:"named,omitempty"`
}

var (
	errJournalHeld = errors.New("another mailcheck uses this state folder: stop that one first")
	errJournalRead = errors.New("the journal of sent test mail does not read, so nothing is sent: see journal.json in the state folder")
	errPrivate     = errors.New("a folder of mailcheck's is not private to this user: it needs the rights 700")
)

// Every delivery of the last days, by key, in one private file that is replaced as a whole. One process holds it.
// Safe for concurrent use.
type Journal struct {
	path string
	lock *os.File

	stateLock sync.Mutex
	entries   map[string]*Entry
}

// The key of one delivery.
func deliveryKey(day string, route monitor.MailAuthRoute) string {
	return day + " " + route.Address.String() + " " + route.Provider
}

// folder, made if it isn't there, and an error unless it is this user's alone.
func privateFolder(folder string) error {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return errPrivate
	}
	info, err := os.Lstat(folder)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return errPrivate
	}
	stat := &unix.Stat_t{}
	if unix.Lstat(folder, stat) != nil || stat.Uid != uint32(os.Geteuid()) {
		return errPrivate
	}
	return nil
}

// Opens folder's journal, and holds it until Close. What the last run was sending when it ended is uncertain from now on.
func OpenJournal(folder string) (*Journal, error) {
	if err := privateFolder(folder); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(folder, "journal.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, errPrivate
	}
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		lock.Close()
		return nil, errJournalHeld
	}
	self := &Journal{path: filepath.Join(folder, "journal.json"), lock: lock, entries: map[string]*Entry{}}
	data, err := os.ReadFile(self.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil || json.Unmarshal(data, &self.entries) != nil:
		lock.Close()
		return nil, errJournalRead
	}
	for key, entry := range self.entries {
		if entry == nil {
			lock.Close()
			return nil, errJournalRead
		}
		if entry.State == stateSending {
			self.entries[key] = &Entry{State: stateUncertain, Time: entry.Time}
		}
	}
	if err := self.save(); err != nil {
		lock.Close()
		return nil, err
	}
	return self, nil
}

func (self *Journal) Close() {
	self.lock.Close()
}

// A copy of key's entry, nil for none.
func (self *Journal) get(key string) *Entry {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if entry := self.entries[key]; entry != nil {
		copied := *entry
		return &copied
	}
	return nil
}

// Every entry, copied.
func (self *Journal) all() map[string]*Entry {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entries := map[string]*Entry{}
	for key, entry := range self.entries {
		copied := *entry
		entries[key] = &copied
	}
	return entries
}

// Sets key's entry, or removes it with nil. It holds in memory even where the disk refuses it, so this run repeats
// nothing; the error then stops a send that has not begun.
func (self *Journal) put(key string, entry *Entry) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if entry == nil {
		delete(self.entries, key)
	} else {
		copied := *entry
		self.entries[key] = &copied
	}
	return self.save()
}

// Writes the file and waits for the disk. Called under stateLock, or before the journal is shared.
func (self *Journal) save() error {
	data, err := json.MarshalIndent(self.entries, "", " ")
	if err != nil {
		return err
	}
	return writePrivateFile(self.path, data)
}

// Replaces path as a whole by data, for this user alone, and returns once the disk has it.
func writePrivateFile(path string, data []byte) (err error) {
	failed := errors.New("a file in the state folder can't be written")
	folder := filepath.Dir(path)
	// CreateTemp gives the file the rights 600
	file, err := os.CreateTemp(folder, "."+filepath.Base(path)+".*")
	if err != nil {
		return failed
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		os.Remove(file.Name())
		return failed
	}
	parent, err := os.Open(folder)
	if err != nil {
		return failed
	}
	defer parent.Close()
	if parent.Sync() != nil {
		return failed
	}
	return nil
}
