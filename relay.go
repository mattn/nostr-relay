package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/fiatjaf/eventstore"
	"github.com/fiatjaf/eventstore/firestore"
	"github.com/fiatjaf/eventstore/mysql"
	"github.com/fiatjaf/eventstore/opensearch"
	"github.com/fiatjaf/eventstore/postgresql"
	"github.com/fiatjaf/eventstore/sqlite3"
	"github.com/fiatjaf/eventstore/turso"
	"github.com/fiatjaf/relayer/v2"
	"github.com/jmoiron/sqlx"
	"github.com/kelseyhightower/envconfig"
	"github.com/nbd-wtf/go-nostr"
	"github.com/nbd-wtf/go-nostr/nip11"
	"github.com/nbd-wtf/go-nostr/nip13"
	"github.com/nbd-wtf/go-nostr/nip70"
)

type Relay struct {
	driverName        string
	sqlite3Storage    *sqlite3.SQLite3Backend
	tursoStorage      *turso.TursoBackend
	postgresStorage   *postgresql.PostgresBackend
	mysqlStorage      *mysql.MySQLBackend
	opensearchStorage *opensearch.OpensearchStorage
	firestoreStorage  *firestore.FirestoreBackend
	storeWithHooks    eventstore.Store
	customSearchURL   string
	notifier          eventstore.Notifier // set when REDIS_URL is given; takes precedence over the backend's
	initStoreOnce     sync.Once

	serviceURL string
	lists      atomic.Pointer[relayLists]
}

type relayLists struct {
	allowlist map[string]struct{}
	blocklist map[string]struct{}
}

func (r *Relay) Name() string {
	return "nostr-relay"
}

func (r *Relay) DB() *sqlx.DB {
	switch r.driverName {
	case "sqlite3":
		return r.sqlite3Storage.DB
	case "turso":
		return r.tursoStorage.DB
	case "postgresql":
		return r.postgresStorage.DB
	case "mysql":
		return r.mysqlStorage.DB
	case "opensearch", "firestore":
		return nil
	default:
		panic("unsupported backend driver")
	}
}

func (r *Relay) ServiceURL() string {
	return r.serviceURL
}

func (r *Relay) Storage(ctx context.Context) eventstore.Store {
	r.initStoreOnce.Do(func() {
		var baseStore eventstore.Store
		switch r.driverName {
		case "sqlite3":
			baseStore = r.sqlite3Storage
		case "turso":
			baseStore = r.tursoStorage
		case "postgresql":
			baseStore = r.postgresStorage
		case "mysql":
			baseStore = r.mysqlStorage
		case "opensearch":
			baseStore = r.opensearchStorage
		case "firestore":
			baseStore = r.firestoreStorage
		default:
			panic("unsupported backend driver")
		}

		store := &relayStore{Store: baseStore}
		notifier := r.notifier
		if notifier == nil {
			notifier, _ = baseStore.(eventstore.Notifier)
		}
		if notifier != nil {
			r.storeWithHooks = &notifyingRelayStore{relayStore: store, notifier: notifier}
		} else {
			r.storeWithHooks = store
		}
	})
	return r.storeWithHooks
}

// notifyingRelayStore exposes eventstore.Notifier on the store, so that several
// instances push each other's events to their subscribers: either the Redis
// notifier when one is configured, or the backend's own (e.g. postgresql's
// LISTEN/NOTIFY), which wrapping it in relayStore would otherwise hide. It is
// only used when there is a notifier, since relayer would otherwise route all
// deliveries through it.
type notifyingRelayStore struct {
	*relayStore
	notifier eventstore.Notifier
}

func (s *notifyingRelayStore) Notify(ctx context.Context, evt *nostr.Event) error {
	return s.notifier.Notify(ctx, evt)
}

func (s *notifyingRelayStore) Notifications(ctx context.Context) (<-chan *nostr.Event, error) {
	return s.notifier.Notifications(ctx)
}

// relayStore wraps eventstore.Store and implements AdvancedSaver with pushover notification.
type relayStore struct {
	eventstore.Store
}

func (s *relayStore) BeforeSave(ctx context.Context, evt *nostr.Event) {}

// sanitizeFilter reconciles empty filter lists, which the underlying backends
// either reject as errors or treat as absent, with NIP-01 and go-nostr's
// Filter.Matches semantics:
//
//   - a non-nil but empty list (e.g. {"kinds": []} or {"#e": []}) can never match
//     any event, so the filter is unsatisfiable and the caller should return no
//     results;
//   - a nil value list (e.g. {"#e": null}) is treated as no constraint, so the tag
//     entry is dropped before the filter reaches the backend (which would otherwise
//     fail the whole query with "empty tag set").
//
// It returns the (possibly tag-pruned) filter and whether it is unsatisfiable.
func sanitizeFilter(filter nostr.Filter) (nostr.Filter, bool) {
	if (filter.IDs != nil && len(filter.IDs) == 0) ||
		(filter.Authors != nil && len(filter.Authors) == 0) ||
		(filter.Kinds != nil && len(filter.Kinds) == 0) {
		return filter, true
	}
	hasNil := false
	for _, values := range filter.Tags {
		if values == nil {
			hasNil = true
			continue
		}
		if len(values) == 0 {
			return filter, true
		}
	}
	if hasNil {
		cleaned := make(nostr.TagMap, len(filter.Tags))
		for name, values := range filter.Tags {
			if values != nil {
				cleaned[name] = values
			}
		}
		filter.Tags = cleaned
	}
	return filter, false
}

// giftWrapKinds are NIP-59 gift wraps: stored (1059) and ephemeral (21059).
var giftWrapKinds = []int{nostr.KindGiftWrap, 21059}

// authStatus reports the pubkey the connection behind ctx has authenticated
// as ("" if none), and false when ctx does not come from a connection.
var authStatus = relayer.GetAuthStatus

// giftWrapViewer reports whether the results of filter must be restricted to
// the gift wraps addressed to the connection's authenticated pubkey, which it
// returns: gift wraps are only served to their recipients (NIP-59), and that
// has to hold for filters without kinds too, not just for the ones relayer
// checks. Queries not made on behalf of a connection are left alone.
func giftWrapViewer(ctx context.Context, filter nostr.Filter) (string, bool) {
	pubkey, ok := authStatus(ctx)
	if !ok {
		return "", false
	}
	if len(filter.Kinds) > 0 && !slices.ContainsFunc(filter.Kinds, isGiftWrapKind) {
		return "", false
	}
	if p, has := filter.Tags["p"]; pubkey != "" && has && len(p) == 1 && p[0] == pubkey {
		// every gift wrap this can match is addressed to the viewer
		return "", false
	}
	return pubkey, true
}

func isGiftWrapKind(kind int) bool {
	return slices.Contains(giftWrapKinds, kind)
}

// visibleTo reports whether evt may be served to a connection authenticated
// as pubkey ("" if unauthenticated).
func visibleTo(evt *nostr.Event, pubkey string) bool {
	if !isGiftWrapKind(evt.Kind) {
		return true
	}
	return pubkey != "" && evt.Tags.ContainsAny("p", []string{pubkey})
}

// giftWrapOnly narrows filter to the gift wrap kinds it can match.
func giftWrapOnly(filter nostr.Filter) (nostr.Filter, bool) {
	kinds := giftWrapKinds
	if len(filter.Kinds) > 0 {
		kinds = nil
		for _, kind := range filter.Kinds {
			if isGiftWrapKind(kind) && !slices.Contains(kinds, kind) {
				kinds = append(kinds, kind)
			}
		}
		if len(kinds) == 0 {
			return filter, false
		}
	}
	filter.Kinds = kinds
	return filter, true
}

// addressedTo narrows filter to the events p-tagging pubkey. It reports false
// when that cannot be expressed as a single filter: no pubkey, or a "p"
// condition that does not already allow it.
func addressedTo(filter nostr.Filter, pubkey string) (nostr.Filter, bool) {
	if pubkey == "" {
		return filter, false
	}
	if p, has := filter.Tags["p"]; has && !slices.Contains(p, pubkey) {
		return filter, false
	}
	tags := make(nostr.TagMap, len(filter.Tags)+1)
	for name, values := range filter.Tags {
		tags[name] = values
	}
	tags["p"] = []string{pubkey}
	filter.Tags = tags
	return filter, true
}

// maxGiftWrapPages bounds how many times queryVisibleEvents goes back to the
// backend to make up for gift wraps it had to drop.
const maxGiftWrapPages = 10

// queryVisibleEvents runs filter but leaves out the gift wraps pubkey may not
// see. The backend applies the limit before they are dropped, so the hidden
// ones would take the place of events the client is entitled to: whenever a
// page lost some, the next one is read from where it ended (the backends
// return newest first) until the limit is made up or the events run out.
func (s *relayStore) queryVisibleEvents(ctx context.Context, filter nostr.Filter, pubkey string) (chan *nostr.Event, error) {
	first, err := s.Store.QueryEvents(ctx, filter)
	if err != nil {
		return nil, err
	}
	ch := make(chan *nostr.Event)
	go func() {
		defer close(ch)
		page := first
		want := filter.Limit // 0: whatever the backend caps the first page at
		asked := want
		sent := 0
		seen := map[string]struct{}{}
		for pages := 1; ; pages++ {
			read, fresh, hidden, atOldest := 0, 0, 0, 0
			var oldest nostr.Timestamp
			for evt := range page {
				read++
				if read == 1 || evt.CreatedAt < oldest {
					oldest, atOldest = evt.CreatedAt, 0
				}
				if evt.CreatedAt == oldest {
					atOldest++
				}
				if _, dup := seen[evt.ID]; dup {
					continue
				}
				seen[evt.ID] = struct{}{}
				fresh++
				if !visibleTo(evt, pubkey) {
					hidden++
					continue
				}
				if want > 0 && sent >= want {
					continue
				}
				select {
				case ch <- evt:
					sent++
				case <-ctx.Done():
					for range page {
					}
					return
				}
			}
			if pages == 1 && want == 0 {
				want, asked = read, read
			}
			// stop once nothing was hidden, the limit is met, the backend ran
			// out (a short page), or a page brought nothing new
			if hidden == 0 || sent >= want || read < asked || fresh == 0 || pages >= maxGiftWrapPages {
				return
			}
			// carry on from the oldest timestamp read, where the events
			// already read come back first; pages double, as the hidden gift
			// wraps may well go on, up to what the backend returns at most
			next := filter
			next.Until = &oldest
			next.Limit = min(2*asked+atOldest, relayLimitationDocument.MaxLimit)
			asked = next.Limit
			if page, err = s.Store.QueryEvents(ctx, next); err != nil {
				return
			}
		}
	}()
	return ch, nil
}

// QueryEvents applies sanitizeFilter so an unsatisfiable tag filter yields an empty
// result set instead of letting the backend fail the query with "empty tag set".
func (s *relayStore) QueryEvents(ctx context.Context, filter nostr.Filter) (chan *nostr.Event, error) {
	filter, unsatisfiable := sanitizeFilter(filter)
	if unsatisfiable {
		ch := make(chan *nostr.Event)
		close(ch)
		return ch, nil
	}
	if pubkey, restricted := giftWrapViewer(ctx, filter); restricted {
		return s.queryVisibleEvents(ctx, filter, pubkey)
	}
	return s.Store.QueryEvents(ctx, filter)
}

// CountEvents implements NIP-45 COUNT and applies the same empty-tag-set handling
// as QueryEvents. Wrapping the backend in relayStore hides the underlying
// eventstore.Counter, so we re-expose it here and delegate to the backend.
func (s *relayStore) CountEvents(ctx context.Context, filter nostr.Filter) (int64, error) {
	return s.CountEventsFilters(ctx, nostr.Filters{filter})
}

// CountEventsFilters implements NIP-45 counting over several filters at once,
// where an event matching more than one of them is counted only once. As with
// CountEvents, wrapping the backend hides the method, so it is re-exposed here.
// A backend that cannot evaluate the union falls back to summing the filters,
// which is exact as long as they do not overlap.
func (s *relayStore) CountEventsFilters(ctx context.Context, filters nostr.Filters) (int64, error) {
	sanitized := make(nostr.Filters, 0, len(filters))
	for _, filter := range filters {
		filter, unsatisfiable := sanitizeFilter(filter)
		if unsatisfiable {
			continue
		}
		sanitized = append(sanitized, filter)
	}

	total, err := s.countUnion(ctx, sanitized)
	if err != nil {
		return 0, err
	}

	// Gift wraps the connection may not see must not be counted either, or
	// COUNT would reveal what REQ hides: take away the ones matching any
	// filter, less those addressed to the authenticated pubkey.
	var wraps, own nostr.Filters
	pubkey := ""
	for _, filter := range sanitized {
		viewer, restricted := giftWrapViewer(ctx, filter)
		if !restricted {
			continue
		}
		pubkey = viewer
		wrap, ok := giftWrapOnly(filter)
		if !ok {
			continue
		}
		wraps = append(wraps, wrap)
		if mine, ok := addressedTo(wrap, pubkey); ok {
			own = append(own, mine)
		}
	}
	if len(wraps) == 0 {
		return total, nil
	}
	hidden, err := s.countUnion(ctx, wraps)
	if err != nil {
		return 0, err
	}
	if len(own) > 0 {
		visible, err := s.countUnion(ctx, own)
		if err != nil {
			return 0, err
		}
		hidden -= visible
	}
	if total -= hidden; total < 0 {
		total = 0
	}
	return total, nil
}

// countUnion counts the events matching any of the (sanitized) filters.
func (s *relayStore) countUnion(ctx context.Context, sanitized nostr.Filters) (int64, error) {
	if len(sanitized) == 0 {
		return 0, nil
	}
	if union, ok := s.Store.(relayer.FiltersCounter); ok && len(sanitized) > 1 {
		return union.CountEventsFilters(ctx, sanitized)
	}

	counter, ok := s.Store.(eventstore.Counter)
	if !ok {
		return 0, fmt.Errorf("counting is not supported by this backend")
	}
	total := int64(0)
	for _, filter := range sanitized {
		count, err := counter.CountEvents(ctx, filter)
		if err != nil {
			return 0, err
		}
		total += count
	}
	return total, nil
}

func (s *relayStore) AfterSave(evt *nostr.Event) {
	// NIP-56: Reporting (kind 1984)
	if evt.Kind != 1984 {
		return
	}

	pushoverToken := os.Getenv("PUSHOVER_TOKEN")
	pushoverUser := os.Getenv("PUSHOVER_USER")
	if pushoverToken == "" || pushoverUser == "" {
		return
	}

	var reportedPubkey, reportedEvent, reportType string
	for _, tag := range evt.Tags {
		if len(tag) >= 2 {
			switch tag[0] {
			case "p":
				reportedPubkey = tag[1]
				if len(tag) >= 3 {
					reportType = tag[2]
				}
			case "e":
				reportedEvent = tag[1]
				if len(tag) >= 3 {
					reportType = tag[2]
				}
			}
		}
	}

	message := fmt.Sprintf("Reporter: %s\nType: %s\nPubkey: %s\nEvent: %s\n%s",
		evt.PubKey, reportType, reportedPubkey, reportedEvent, evt.Content)

	go func() {
		form := url.Values{}
		form.Set("token", pushoverToken)
		form.Set("user", pushoverUser)
		form.Set("title", "Nostr Report (kind 1984)")
		form.Set("message", message)

		resp, err := http.PostForm("https://api.pushover.net/1/messages.json", form)
		if err != nil {
			slog.Error("failed to send pushover notification", "error", err)
			return
		}
		resp.Body.Close()
		slog.Info("pushover notification sent", "status", resp.StatusCode, "reporter", evt.PubKey)
	}()
}

func (r *Relay) performCustomSearch(ctx context.Context, search string, filter nostr.Filter) (chan *nostr.Event, error) {
	req, err := http.NewRequest("POST", r.customSearchURL, strings.NewReader(search))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/plain")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}

	ch := make(chan *nostr.Event)
	go func() {
		defer close(ch)
		defer resp.Body.Close()
		dec := json.NewDecoder(resp.Body)
		for dec.More() {
			var evt nostr.Event
			if err := dec.Decode(&evt); err != nil {
				return
			}
			ch <- &evt
		}
	}()
	return ch, nil
}

func (r *Relay) Init() error {
	return nil
}

func (r *Relay) AcceptEvent(ctx context.Context, evt *nostr.Event) (bool, string) {
	if evt.CreatedAt > nostr.Now()+30*60 {
		return false, ""
	}

	if nip70.IsProtected(*evt) {
		pubkey, ok := relayer.GetAuthStatus(ctx)
		if !ok {
			return false, "auth-required: need to authenticate"
		}
		if evt.PubKey != pubkey {
			return false, "auth-required: need to authenticate"
		}
	}

	// NIP-26: Delegated Event Signing validation
	if !validateDelegation(evt) {
		return false, "invalid: malformed delegation"
	}

	if minPow := relayLimitationDocument.MinPowDifficulty; minPow > 0 {
		if pow := nip13.Difficulty(evt.ID); pow < minPow {
			return false, fmt.Sprintf("pow: difficulty %d is less than %d", pow, minPow)
		}
	}

	// NIP-65: Relay List Metadata validation
	if evt.Kind == 10002 {
		if !validateRelayListMetadata(evt) {
			return false, "invalid: malformed relay list metadata"
		}
	}

	lists := r.currentLists()
	if _, blocked := lists.blocklist[evt.PubKey]; blocked {
		return false, ""
	}
	if len(lists.allowlist) > 0 {
		if _, allowed := lists.allowlist[evt.PubKey]; !allowed {
			return false, ""
		}
	}
	if len(evt.Content) > relayLimitationDocument.MaxContentLength {
		return false, ""
	}

	// The address travels with the event so a single log line answers who
	// sent what, instead of leaving that to be reconstructed from the
	// connection lines by timestamp.
	ip, _ := relayer.GetIP(ctx)
	slog.Debug("AcceptEvent", "ip", ip, "event", []any{"EVENT", evt})
	return true, ""
}

func (r *Relay) AcceptReq(ctx context.Context, id string, filters nostr.Filters, auth string) bool {
	if len(filters) > 200 {
		slog.Debug("AcceptReq", "limit", fmt.Sprintf("filters is limited as %d (but %d)", 200, len(filters)))
		return false
	}
	slog.Debug("AcceptReq", "req", []any{"REQ", id, filters})
	return true
}

var relayLimitationDocument = &nip11.RelayLimitationDocument{
	MaxMessageLength: 524288,
	MaxSubscriptions: 20,    //
	MaxLimit:         500,   //
	MaxSubidLength:   100,   //
	MaxEventTags:     1000,  //
	MaxContentLength: 16384, //
	MinPowDifficulty: 0,     // No PoW requirement
	AuthRequired:     false,
	PaymentRequired:  false,
}

func (r *Relay) GetNIP11InformationDocument() nip11.RelayInformationDocument {
	info := nip11.RelayInformationDocument{
		Name:           "nostr-relay",
		Description:    "relay powered by the relayer framework",
		PubKey:         "2c7cc62a697ea3a7826521f3fd34f0cb273693cbe5e9310f35449f43622a5cdc",
		Contact:        "mattn.jp@gmail.com",
		SupportedNIPs:  supportedNIPs,
		Software:       "https://github.com/mattn/nostr-relay",
		Icon:           "https://nostr.compile-error.net/logo.png",
		Version:        version,
		Limitation:     relayLimitationDocument,
		RelayCountries: []string{"JP"},
		LanguageTags:   []string{},
		Tags:           []string{},
		PostingPolicy:  "",
		PaymentsURL:    "",
		Fees: &nip11.RelayFeesDocument{
			Admission: []struct {
				Amount int    "json:\"amount\""
				Unit   string "json:\"unit\""
			}{},
		},
	}
	if err := envconfig.Process("NOSTR_RELAY", &info); err != nil {
		log.Fatalf("failed to read from env: %v", err)
	}
	return info
}

func (r *Relay) Infof(format string, v ...any) {
	slog.Info(fmt.Sprintf(format, v...))
}

func (r *Relay) Warningf(format string, v ...any) {
	slog.Warn(fmt.Sprintf(format, v...))
}

func (r *Relay) Errorf(format string, v ...any) {
	msg := fmt.Sprintf(format, v...)
	switch {
	case strings.Contains(msg, "context canceled"):
		// client disconnected mid-query — not an error
		return
	case strings.Contains(msg, "too many kinds"):
		slog.Warn(msg)
		return
	}
	slog.Error(msg)
}

type Info struct {
	Version       string `json:"version"`
	NumEvents     int64  `json:"num_events"`
	NumSessions   int64  `json:"num_sessions"`
	SupportedNIPs []any  `json:"supported_nips"`
}

func (r *Relay) ready() {
	db := r.DB()
	if db == nil {
		return
	}

	_, err := db.Exec(`
    CREATE TABLE IF NOT EXISTS blocklist (
      pubkey text NOT NULL
    );
    `)
	if err != nil {
		log.Fatalf("failed to create server: %v", err)
	}
	_, err = db.Exec(`
    CREATE TABLE IF NOT EXISTS allowlist (
      pubkey text NOT NULL
    );
    `)
	if err != nil {
		log.Fatalf("failed to create server: %v", err)
	}
	r.reload()
}

func (r *Relay) reload() {
	db := r.DB()
	if db == nil {
		return
	}

	rows, err := db.Query(`
    SELECT pubkey FROM blocklist
    `)
	if err != nil {
		log.Printf("failed to create server: %v", err)
		return
	}
	defer rows.Close()

	blocklist := make(map[string]struct{})
	for rows.Next() {
		var pubkey string
		err := rows.Scan(&pubkey)
		if err != nil {
			return
		}
		blocklist[pubkey] = struct{}{}
	}

	rows, err = db.Query(`
    SELECT pubkey FROM allowlist
    `)
	if err != nil {
		log.Printf("failed to create server: %v", err)
		return
	}
	defer rows.Close()

	allowlist := make(map[string]struct{})
	for rows.Next() {
		var pubkey string
		err := rows.Scan(&pubkey)
		if err != nil {
			return
		}
		allowlist[pubkey] = struct{}{}
	}

	r.lists.Store(&relayLists{
		allowlist: allowlist,
		blocklist: blocklist,
	})
}

func (r *Relay) currentLists() *relayLists {
	if lists := r.lists.Load(); lists != nil {
		return lists
	}
	return &relayLists{}
}
