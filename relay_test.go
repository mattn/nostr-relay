package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/fiatjaf/eventstore"
	"github.com/fiatjaf/eventstore/postgresql"
	"github.com/fiatjaf/eventstore/slicestore"
	"github.com/fiatjaf/eventstore/sqlite3"
	"github.com/nbd-wtf/go-nostr"
)

// The store wrapper must expose Notifier exactly when there is one, either
// configured (Redis) or built into the backend: relayer routes every delivery
// through it if present, so exposing it without one would make NewServer fail.
func TestStorageExposesNotifier(t *testing.T) {
	redis := &redisNotifier{}
	pg := &postgresql.PostgresBackend{}
	for _, tt := range []struct {
		name  string
		relay *Relay
		want  eventstore.Notifier // nil when none must be exposed
	}{
		{"postgresql", &Relay{driverName: "postgresql", postgresStorage: pg}, pg},
		{"sqlite3", &Relay{driverName: "sqlite3", sqlite3Storage: &sqlite3.SQLite3Backend{}}, nil},
		// the configured Redis notifier works on any driver and wins over the backend's
		{"sqlite3+redis", &Relay{driverName: "sqlite3", sqlite3Storage: &sqlite3.SQLite3Backend{}, notifier: redis}, redis},
		{"postgresql+redis", &Relay{driverName: "postgresql", postgresStorage: pg, notifier: redis}, redis},
	} {
		store := tt.relay.Storage(context.Background())
		if _, exposed := store.(eventstore.Notifier); exposed != (tt.want != nil) {
			t.Errorf("%s: Notifier exposed = %v, want %v", tt.name, exposed, tt.want != nil)
		}
		if s, ok := store.(*notifyingRelayStore); ok && s.notifier != tt.want {
			t.Errorf("%s: notifier = %T, want %T", tt.name, s.notifier, tt.want)
		}
		if _, ok := tt.relay.Storage(context.Background()).(eventstore.Counter); !ok {
			t.Errorf("%s: Counter no longer exposed", tt.name)
		}
	}
}

// NIP-01: an empty filter list matches nothing and must not be treated as absent.
func TestSanitizeFilterEmptyLists(t *testing.T) {
	for _, tt := range []struct {
		json          string
		unsatisfiable bool
	}{
		{`{"limit":3}`, false},
		{`{"kinds":[]}`, true},
		{`{"authors":[]}`, true},
		{`{"ids":[]}`, true},
		{`{"#e":[]}`, true},
		{`{"#t":[],"kinds":[1]}`, true},
		{`{"kinds":[1],"authors":["` + strings.Repeat("a", 64) + `"]}`, false},
	} {
		var filter nostr.Filter
		if err := json.Unmarshal([]byte(tt.json), &filter); err != nil {
			t.Fatalf("%s: %v", tt.json, err)
		}
		if _, got := sanitizeFilter(filter); got != tt.unsatisfiable {
			t.Errorf("%s: unsatisfiable = %v, want %v", tt.json, got, tt.unsatisfiable)
		}
	}
}

// Gift wraps (NIP-59) are only served to the pubkeys they are addressed to,
// for filters without kinds as well, without taking up the limit and without
// showing up in COUNT.
func TestGiftWrapsHiddenFromOthers(t *testing.T) {
	recipient := strings.Repeat("a", 64)
	stranger := strings.Repeat("b", 64)
	backend := &slicestore.SliceStore{}
	backend.Init()
	ctx := context.Background()
	var wraps []string
	for i := 0; i < 12; i++ {
		evt := &nostr.Event{
			ID:        fmt.Sprintf("%064x", i),
			PubKey:    strings.Repeat("c", 64),
			CreatedAt: nostr.Timestamp(1000 + i),
			Kind:      1,
			Tags:      nostr.Tags{{"p", recipient}},
		}
		if i >= 2 {
			// the newest ten are gift wraps, so they would fill a page
			evt.Kind = nostr.KindGiftWrap
			wraps = append(wraps, evt.ID)
		}
		backend.SaveEvent(ctx, evt)
	}
	store := &relayStore{Store: backend}

	defer func(orig func(context.Context) (string, bool)) { authStatus = orig }(authStatus)
	as := func(pubkey string) context.Context {
		authStatus = func(context.Context) (string, bool) { return pubkey, true }
		return ctx
	}
	query := func(ctx context.Context, filter nostr.Filter) []string {
		ch, err := store.QueryEvents(ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for evt := range ch {
			ids = append(ids, evt.ID)
		}
		return ids
	}
	count := func(ctx context.Context, filters ...nostr.Filter) int64 {
		n, err := store.CountEventsFilters(ctx, filters)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	byP := nostr.Filter{Tags: nostr.TagMap{"p": {recipient}}}
	limited := byP
	limited.Limit = 1

	for _, viewer := range []string{"", stranger} {
		ctx := as(viewer)
		if got := query(ctx, limited); len(got) != 1 || got[0] != fmt.Sprintf("%064x", 1) {
			t.Errorf("viewer %q: limit 1 got %v, want the newest kind 1", viewer, got)
		}
		if got := query(ctx, byP); len(got) != 2 {
			t.Errorf("viewer %q: got %d events, want 2", viewer, len(got))
		}
		if got := query(ctx, nostr.Filter{IDs: wraps[:1]}); len(got) != 0 {
			t.Errorf("viewer %q: gift wrap served by id", viewer)
		}
		if n := count(ctx, byP); n != 2 {
			t.Errorf("viewer %q: COUNT = %d, want 2", viewer, n)
		}
		if n := count(ctx, nostr.Filter{Kinds: []int{nostr.KindGiftWrap}, Tags: byP.Tags}); n != 0 {
			t.Errorf("viewer %q: COUNT of gift wraps = %d, want 0", viewer, n)
		}
		if n := count(ctx, byP, nostr.Filter{Kinds: []int{5}}); n != 2 {
			t.Errorf("viewer %q: COUNT of two filters = %d, want 2", viewer, n)
		}
	}

	ctx = as(recipient)
	if got := query(ctx, limited); len(got) != 1 || got[0] != wraps[len(wraps)-1] {
		t.Errorf("recipient: limit 1 got %v, want the newest gift wrap", got)
	}
	if got := query(ctx, nostr.Filter{}); len(got) != 12 {
		t.Errorf("recipient: got %d events, want 12", len(got))
	}
	if n := count(ctx, nostr.Filter{}); n != 12 {
		t.Errorf("recipient: COUNT = %d, want 12", n)
	}

	// queries not made for a connection (e.g. internal) are not restricted
	authStatus = func(context.Context) (string, bool) { return "", false }
	if got := query(ctx, nostr.Filter{}); len(got) != 12 {
		t.Errorf("internal: got %d events, want 12", len(got))
	}
}
