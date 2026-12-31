// The keys of the contracts' user side without a database: their bounds, that
// nothing prints or keeps one, and the periods they are drawn for. What several
// processes and a real table do is in contract_user_key_db_test.go.
package model

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// The one setting of a key's length has bounds at both ends, divides a day, and
// keeps the times that hang on it in order. At its default a key is gone two
// hours after its hour began.
func TestContractUserKeySettingsAreBounded(t *testing.T) {
	settings := DefaultContractUserKeySettings()
	if settings.SealTime != time.Hour || settings.SealTime+settings.OpenTime != 2*time.Hour {
		t.Fatalf("the default key lives %s", settings.SealTime+settings.OpenTime)
	}
	if settings.OpenTime < DefaultContractExpiration {
		t.Fatalf("a key opens %s after its period, and a contract lives %s", settings.OpenTime, DefaultContractExpiration)
	}
	for _, valid := range []*ContractUserKeySettings{settings, defaultContractUserJudgeKeySettings()} {
		if err := valid.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		change func(settings *ContractUserKeySettings)
		valid  bool
	}{
		"the shortest":           {func(s *ContractUserKeySettings) { s.SealTime = 15 * time.Minute }, true},
		"below the shortest":     {func(s *ContractUserKeySettings) { s.SealTime = 15*time.Minute - 1 }, false},
		"the longest":            {func(s *ContractUserKeySettings) { s.SealTime = 24 * time.Hour }, true},
		"past the longest":       {func(s *ContractUserKeySettings) { s.SealTime = 24*time.Hour + 1 }, false},
		"none":                   {func(s *ContractUserKeySettings) { s.SealTime = 0 }, false},
		"not a part of a day":    {func(s *ContractUserKeySettings) { s.SealTime = 7 * time.Hour }, false},
		"ends before its period": {func(s *ContractUserKeySettings) { s.OpenTime = -1 }, false},
		"drawn a period ahead":   {func(s *ContractUserKeySettings) { s.DrawAhead = s.SealTime }, false},
		"never refreshed":        {func(s *ContractUserKeySettings) { s.RefreshInterval = 0 }, false},
	} {
		changed := DefaultContractUserKeySettings()
		c.change(changed)
		if err := changed.Validate(); (err == nil) != c.valid {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func testContractUserKey(t testing.TB, fill byte) (*contractUserKey, []byte) {
	t.Helper()
	bytes := bytes.Repeat([]byte{fill}, 32)
	secret, err := newContractUserSecret(bytes)
	if err != nil {
		t.Fatal(err)
	}
	return &contractUserKey{id: server.NewId(), purpose: contractUserKeySeal, secret: secret}, bytes
}

// No format, encoding or error shows a key, however deep it is in a value.
func TestContractUserKeyIsNeverPrinted(t *testing.T) {
	key, secret := testContractUserKey(t, 0xa7)
	keyring := newContractUserKeyring(contractUserKeySeal, DefaultContractUserKeySettings())
	keyring.keys[key.id] = key
	type holder struct {
		Key     *contractUserKey
		Secret  *contractUserSecret
		Keyring *contractUserKeyring
	}
	texts := []string{}
	for _, value := range []any{key, key.secret, keyring, &holder{key, key.secret, keyring}, []*contractUserKey{key}, map[string]*contractUserSecret{"key": key.secret}, fmt.Errorf("failed: %v %v", key, key.secret)} {
		for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%p", "%T"} {
			texts = append(texts, fmt.Sprintf(format, value))
		}
	}
	for _, value := range []any{key.secret, map[string]any{"secret": key.secret}} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, string(encoded))
	}
	forms := []string{string(secret), hex.EncodeToString(secret), strings.ToUpper(hex.EncodeToString(secret)),
		strings.Trim(fmt.Sprint(secret), "[]"), strings.Trim(fmt.Sprintf("%#v", secret), "[]byte{}")}
	for _, text := range texts {
		for _, form := range forms {
			// 8 of the 32 bytes are already too many
			if strings.Contains(text, form[:len(form)/4]) {
				t.Fatalf("a key is printed: %s", text)
			}
		}
	}
	if got := fmt.Sprint(key.secret); got != contractUserSecretWord {
		t.Fatalf("a secret prints %q", got)
	}
}

// A wiped secret is gone from the memory it was in, for everybody who holds the
// key, and a wipe waits for a use under way.
func TestContractUserSecretWipe(t *testing.T) {
	key, secret := testContractUserKey(t, 0x5b)
	array := key.secret.secret
	using, wiping := make(chan struct{}), make(chan struct{})
	var running sync.WaitGroup
	running.Go(func() {
		if err := key.secret.use(func(held []byte) error {
			close(using)
			<-wiping
			if !bytes.Equal(held, secret) {
				t.Error("the secret went while it was used")
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	})
	<-using
	running.Go(func() {
		close(wiping)
		key.secret.wipe()
	})
	running.Wait()
	if *array != ([32]byte{}) {
		t.Fatal("the secret's memory still holds it")
	}
	if err := key.secret.use(func([]byte) error { return nil }); !errors.Is(err, errContractUserKeyGone) {
		t.Fatalf("a wiped secret was used: %v", err)
	}
	if _, err := key.mark("use", server.NewId()); !errors.Is(err, errContractUserKeyGone) {
		t.Fatalf("a wiped key marked: %v", err)
	}
	key.secret.wipe()
}

// Marks differ by key, by use, by id and by the order of the ids, and repeat
// under the same ones.
func TestContractUserKeyMarks(t *testing.T) {
	first, _ := testContractUserKey(t, 1)
	second, _ := testContractUserKey(t, 2)
	a, b := server.NewId(), server.NewId()
	mark := func(key *contractUserKey, use string, ids ...server.Id) [32]byte {
		t.Helper()
		mark, err := key.mark(use, ids...)
		if err != nil {
			t.Fatal(err)
		}
		return mark
	}
	marks := [][32]byte{mark(first, "pair", a, b), mark(first, "pair", b, a), mark(first, "pair", a), mark(first, "other", a, b), mark(second, "pair", a, b)}
	for i, one := range marks {
		for _, other := range marks[i+1:] {
			if one == other {
				t.Fatal("two different marks are the same")
			}
		}
	}
	if mark(first, "pair", a, b) != marks[0] {
		t.Fatal("a mark does not repeat")
	}
}

// A key is drawn for the period now and, in the last DrawAhead of it, for the
// next; one that covers a period already is enough, whatever its length.
func TestContractUserKeyPeriods(t *testing.T) {
	midnight := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	hourly := newContractUserKeyring(contractUserKeySeal, DefaultContractUserKeySettings())
	daily := newContractUserKeyring(contractUserKeyJudge, defaultContractUserJudgeKeySettings())
	covering := func(start time.Time, length time.Duration) []*contractUserKey {
		return []*contractUserKey{{sealStart: start, sealEnd: start.Add(length)}}
	}
	for name, c := range map[string]struct {
		keyring *contractUserKeyring
		keys    []*contractUserKey
		now     time.Time
		want    []time.Time
	}{
		"at midnight":                       {keyring: hourly, now: midnight, want: []time.Time{midnight}},
		"before midnight":                   {keyring: hourly, now: midnight.Add(-1), want: []time.Time{midnight.Add(-time.Hour), midnight}},
		"mid hour":                          {keyring: hourly, now: midnight.Add(90 * time.Minute), want: []time.Time{midnight.Add(time.Hour)}},
		"just before the next is due":       {keyring: hourly, now: midnight.Add(50*time.Minute - 1), want: []time.Time{midnight}},
		"when the next is due":              {keyring: hourly, now: midnight.Add(50 * time.Minute), want: []time.Time{midnight, midnight.Add(time.Hour)}},
		"held":                              {keyring: hourly, keys: covering(midnight, time.Hour), now: midnight.Add(time.Minute)},
		"held, the next due":                {keyring: hourly, keys: covering(midnight, time.Hour), now: midnight.Add(55 * time.Minute), want: []time.Time{midnight.Add(time.Hour)}},
		"a longer key of an older setting":  {keyring: hourly, keys: covering(midnight, 24*time.Hour), now: midnight.Add(3*time.Hour + 55*time.Minute)},
		"a shorter key of an older setting": {keyring: hourly, keys: covering(midnight, 15*time.Minute), now: midnight.Add(14 * time.Minute)},
		"a shorter key that ended":          {keyring: hourly, keys: covering(midnight, 15*time.Minute), now: midnight.Add(15 * time.Minute), want: []time.Time{midnight}},
		"a day":                             {keyring: daily, now: midnight.Add(23 * time.Hour), want: []time.Time{midnight}},
		"a day, the next due":               {keyring: daily, now: midnight.Add(24*time.Hour - time.Minute), want: []time.Time{midnight, midnight.Add(24 * time.Hour)}},
	} {
		if got := c.keyring.missingPeriods(c.keys, c.now); !slices.EqualFunc(got, c.want, time.Time.Equal) {
			t.Errorf("%s: draws for %v, want %v", name, got, c.want)
		}
	}
	key := hourly.drawKey(midnight)
	if !key.sealEnd.Equal(midnight.Add(time.Hour)) || !key.openEnd.Equal(midnight.Add(2*time.Hour)) {
		t.Fatalf("a key of midnight seals to %s and opens to %s", key.sealEnd, key.openEnd)
	}
	if other := hourly.drawKey(midnight); key.id == other.id || key.secret.equal(other.secret) {
		t.Fatal("two draws are the same")
	}
}
