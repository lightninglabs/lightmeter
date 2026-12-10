package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// newTestStore opens a store backed by a file in a test temp dir.
func newTestStore(t *testing.T) *SQLiteStore {
	t.Helper()

	s, err := NewSQLiteStore(StoreConfig{
		Path: filepath.Join(t.TempDir(), "test.db"),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	return s
}

// TestBookAuthorizeDebit walks the basic bundle lifecycle.
func TestBookAuthorizeDebit(t *testing.T) {
	s := newTestStore(t)

	// Unknown tokens are not found.
	_, found, err := s.Authorize("unknown", 0)
	require.NoError(t, err)
	require.False(t, found)

	_, found, err = s.Debit("unknown", 10, 0)
	require.NoError(t, err)
	require.False(t, found)

	// Booking is idempotent.
	booked, err := s.Book("token1", "glm", 1000, 1500)
	require.NoError(t, err)
	require.True(t, booked)

	booked, err = s.Book("token1", "other", 9999, 9)
	require.NoError(t, err)
	require.False(t, booked)

	b, ok := s.Get("token1")
	require.True(t, ok)
	require.Equal(t, "glm", b.Model)
	require.EqualValues(t, 1500, b.PriceSats)
	require.EqualValues(t, 1000, b.RemainingTokens)
	require.False(t, b.Authorized)

	// Authorization reports the balance and marks the bundle used.
	auth, found, err := s.Authorize("token1", 0)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 1000, auth.Available)

	b, ok = s.Get("token1")
	require.True(t, ok)
	require.True(t, b.Authorized)

	after, found, err := s.Debit("token1", 600, 0)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 400, after.RemainingTokens)

	// A debit larger than the balance leaves it negative, so the overrun
	// stays on record, in the bundle and in the ledger row.
	after, found, err = s.Debit("token1", 600, 0)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, -200, after.RemainingTokens)

	b, ok = s.Get("token1")
	require.True(t, ok)
	require.EqualValues(t, -200, b.RemainingTokens)

	var ledger int64
	require.NoError(t, s.db.QueryRow(`
		SELECT remaining_tokens FROM usage_events
		WHERE token_id = ? ORDER BY id DESC LIMIT 1`, "token1",
	).Scan(&ledger))
	require.EqualValues(t, -200, ledger)

	// An overrun bundle admits nothing more, also with no other request
	// in flight.
	auth, found, err = s.Authorize("token1", 0)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, auth.Admitted)
	require.EqualValues(t, -200, auth.Remaining)
	require.EqualValues(t, -200, auth.Available)

	// It survives a further debit without wrapping back.
	after, _, err = s.Debit("token1", 50, 0)
	require.NoError(t, err)
	require.EqualValues(t, -250, after.RemainingTokens)
}

// TestReservations checks that authorization reservations bound concurrent
// overdraw and are released on debit.
func TestReservations(t *testing.T) {
	s := newTestStore(t)

	_, err := s.Book("token", "glm", 100, 1500)
	require.NoError(t, err)

	// The first request sees the full balance and reserves its
	// estimate.
	auth, found, err := s.Authorize("token", 100)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 100, auth.Available)

	// A concurrent second request sees the balance net of the first
	// reservation.
	auth, found, err = s.Authorize("token", 100)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 0, auth.Available)

	// The report releases the reservation and debits actual usage.
	after, found, err := s.Debit("token", 40, 100)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 60, after.RemainingTokens)

	auth, _, err = s.Authorize("token", 100)
	require.NoError(t, err)
	require.EqualValues(t, 60, auth.Available)
}

// TestAdmissionNeedsTheEstimate checks that a request is admitted only when
// the balance net of other reservations covers its estimate, and that a
// refused request reserves nothing.
func TestAdmissionNeedsTheEstimate(t *testing.T) {
	s := newTestStore(t)
	_, err := s.Book("token", "m", 100, 1)
	require.NoError(t, err)

	auth, _, err := s.Authorize("token", 60)
	require.NoError(t, err)
	require.True(t, auth.Admitted)

	// 40 is available, which a 50 estimate does not fit, though some
	// balance is left.
	auth, _, err = s.Authorize("token", 50)
	require.NoError(t, err)
	require.EqualValues(t, 100, auth.Remaining)
	require.EqualValues(t, 40, auth.Available)
	require.False(t, auth.Admitted)

	// The refused request reserved nothing, so 40 still fits.
	auth, _, err = s.Authorize("token", 40)
	require.NoError(t, err)
	require.True(t, auth.Admitted)
	require.EqualValues(t, 40, auth.Available)

	require.True(t, s.ReservationsExpire())
}

// TestReservationExpiry checks that a reservation whose usage report
// never arrives ages out instead of permanently shrinking the bundle's
// available balance.
func TestReservationExpiry(t *testing.T) {
	s := newTestStore(t)

	_, err := s.Book("token", "glm", 1000, 1500)
	require.NoError(t, err)

	// Reserve most of the bundle.
	auth, _, err := s.Authorize("token", 900)
	require.NoError(t, err)
	require.EqualValues(t, 1000, auth.Available)

	// A second request sees the shrunken availability.
	auth, _, err = s.Authorize("token", 0)
	require.NoError(t, err)
	require.EqualValues(t, 100, auth.Available)

	// Backdate the first reservation past the age bound, as if its
	// usage report was lost. The next authorization sees the full
	// balance again.
	s.mtx.Lock()
	s.reserved["token"][0].at = time.Now().Add(
		-DefaultReservationTTL - time.Minute,
	)
	s.mtx.Unlock()

	auth, _, err = s.Authorize("token", 0)
	require.NoError(t, err)
	require.EqualValues(t, 1000, auth.Available)
}

// TestReservationTTL checks that a reservation is held for the configured
// time, and for the default when none is configured.
func TestReservationTTL(t *testing.T) {
	// held reports whether a reservation of the given age still counts,
	// on a bundle of its own.
	held := func(s *SQLiteStore, age time.Duration) bool {
		t.Helper()

		tokenID := age.String()
		_, err := s.Book(tokenID, "glm", 1000, 1500)
		require.NoError(t, err)

		auth, _, err := s.Authorize(tokenID, 900)
		require.NoError(t, err)
		require.True(t, auth.Admitted)

		s.mtx.Lock()
		last := len(s.reserved[tokenID]) - 1
		s.reserved[tokenID][last].at = time.Now().Add(-age)
		s.mtx.Unlock()

		auth, _, err = s.Authorize(tokenID, 0)
		require.NoError(t, err)

		return auth.Available == 100
	}

	// The default outlasts a request of 20 minutes.
	require.Equal(t, 30*time.Minute, DefaultReservationTTL)
	s := newTestStore(t)
	require.True(t, held(s, 20*time.Minute))

	// A configured bound replaces it, in both directions.
	short, err := NewSQLiteStore(StoreConfig{
		Path:           filepath.Join(t.TempDir(), "short.db"),
		ReservationTTL: 5 * time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, short.Close()) })
	require.True(t, held(short, 4*time.Minute))
	require.False(t, held(short, 6*time.Minute))

	long, err := NewSQLiteStore(StoreConfig{
		Path:           filepath.Join(t.TempDir(), "long.db"),
		ReservationTTL: 2 * time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, long.Close()) })
	require.True(t, held(long, 90*time.Minute))
	require.False(t, held(long, 121*time.Minute))
}

// TestPersistence checks that balances survive a store reopen while
// reservations do not.
func TestPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")

	s, err := NewSQLiteStore(StoreConfig{Path: path})
	require.NoError(t, err)

	_, err = s.Book("token", "glm", 1000, 1500)
	require.NoError(t, err)
	_, _, err = s.Authorize("token", 100)
	require.NoError(t, err)
	_, _, err = s.Debit("token", 250, 0)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	reloaded, err := NewSQLiteStore(StoreConfig{Path: path})
	require.NoError(t, err)
	defer func() { require.NoError(t, reloaded.Close()) }()

	b, ok := reloaded.Get("token")
	require.True(t, ok)
	require.EqualValues(t, 750, b.RemainingTokens)
	require.True(t, b.Authorized)

	// The reservation was in-memory only.
	require.EqualValues(t, 0, b.Reserved)
}

// TestExpireStale checks that only never-authorized bundles are reaped.
func TestExpireStale(t *testing.T) {
	s := newTestStore(t)

	_, err := s.Book("stale", "glm", 1000, 1500)
	require.NoError(t, err)
	_, err = s.Book("used", "glm", 1000, 1500)
	require.NoError(t, err)
	_, _, err = s.Authorize("used", 0)
	require.NoError(t, err)

	// Nothing is younger than a positive TTL.
	require.Equal(t, 0, s.ExpireStale(time.Hour))

	// A negative TTL puts the cutoff in the future, so the
	// never-authorized bundle is reaped and the used one survives.
	require.Equal(t, 1, s.ExpireStale(-time.Hour))

	_, ok := s.Get("stale")
	require.False(t, ok)
	_, ok = s.Get("used")
	require.True(t, ok)
}

// TestUnauthorizedEviction checks the cap on never-authorized bundles.
func TestUnauthorizedEviction(t *testing.T) {
	s, err := NewSQLiteStore(StoreConfig{
		Path:            filepath.Join(t.TempDir(), "test.db"),
		MaxUnauthorized: 2,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	// An authorized bundle never counts against the cap.
	_, err = s.Book("paid", "glm", 1000, 1500)
	require.NoError(t, err)
	_, _, err = s.Authorize("paid", 0)
	require.NoError(t, err)

	for i := 0; i < 4; i++ {
		_, err = s.Book(
			"spam"+string(rune('a'+i)), "glm", 1000, 1500,
		)
		require.NoError(t, err)
	}

	// Only the cap's worth of un-authorized bundles survive, plus the
	// authorized one.
	var unauthorized int
	for _, id := range []string{"spama", "spamb", "spamc", "spamd"} {
		if _, ok := s.Get(id); ok {
			unauthorized++
		}
	}
	require.Equal(t, 2, unauthorized)

	_, ok := s.Get("paid")
	require.True(t, ok)
}

// TestEvictionAgeFloor checks that never-authorized bundles younger than
// the eviction age floor are immune to count-based eviction, so a
// mint-spam burst cannot push out a just-paid bundle before its first
// authorized request.
func TestEvictionAgeFloor(t *testing.T) {
	s, err := NewSQLiteStore(StoreConfig{
		Path:            filepath.Join(t.TempDir(), "test.db"),
		MaxUnauthorized: 2,
		MinEvictionAge:  10 * time.Minute,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	// Four fresh un-paid bundles exceed the cap, but all are younger
	// than the floor, so none is evicted.
	for _, id := range []string{"a", "b", "c", "d"} {
		_, err := s.Book(id, "glm", 1000, 1500)
		require.NoError(t, err)
	}
	for _, id := range []string{"a", "b", "c", "d"} {
		_, ok := s.Get(id)
		require.True(t, ok)
	}

	// Age two of them past the floor. The next booking finds an excess
	// of three over the cap, but only the two aged bundles are
	// candidates, so exactly those are evicted.
	old := time.Now().Add(-time.Hour).Unix()
	_, err = s.db.Exec(
		`UPDATE bundles SET created_at = ?
		 WHERE token_id IN ('a', 'b')`,
		old,
	)
	require.NoError(t, err)

	_, err = s.Book("e", "glm", 1000, 1500)
	require.NoError(t, err)

	for _, id := range []string{"a", "b"} {
		_, ok := s.Get(id)
		require.False(t, ok)
	}
	for _, id := range []string{"c", "d", "e"} {
		_, ok := s.Get(id)
		require.True(t, ok)
	}
}

// TestEventRetention checks that the periodic sweep prunes old usage and
// provider events while leaving bundles untouched.
func TestEventRetention(t *testing.T) {
	s, err := NewSQLiteStore(StoreConfig{
		Path:      filepath.Join(t.TempDir(), "test.db"),
		Retention: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	_, err = s.Book("token", "glm", 1000, 1500)
	require.NoError(t, err)
	_, _, err = s.Debit("token", 100, 0)
	require.NoError(t, err)
	require.NoError(t, s.RecordProviderEvent(ProviderEvent{
		EventID:     "ev-1",
		Model:       "glm",
		TotalTokens: 100,
		Raw:         []byte(`{}`),
	}))

	// Backdate the events past the retention window, then run the sweep
	// through ExpireStale (a fresh store has never pruned, so the first
	// call sweeps).
	old := time.Now().Add(-48 * time.Hour).Unix()
	_, err = s.db.Exec(`UPDATE usage_events SET created_at = ?`, old)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE provider_events SET received_at = ?`, old)
	require.NoError(t, err)

	s.ExpireStale(time.Hour)

	report, err := s.ReconReport(time.Unix(0, 0))
	require.NoError(t, err)
	require.Empty(t, report)

	// The bundle itself survives: only event tables are pruned.
	b, ok := s.Get("token")
	require.True(t, ok)
	require.EqualValues(t, 900, b.RemainingTokens)
}

// TestReconReport checks the usage ledger against ingested provider
// events, including redelivery dedupe.
func TestReconReport(t *testing.T) {
	s := newTestStore(t)

	_, err := s.Book("token", "glm", 1_000_000, 1500)
	require.NoError(t, err)
	_, _, err = s.Debit("token", 500, 0)
	require.NoError(t, err)
	_, _, err = s.Debit("token", 250, 0)
	require.NoError(t, err)

	// Two provider events, one delivered twice.
	ev := ProviderEvent{
		EventID:     "ev-1",
		Model:       "glm",
		TotalTokens: 600,
		Raw:         []byte(`{}`),
	}
	require.NoError(t, s.RecordProviderEvent(ev))
	require.NoError(t, s.RecordProviderEvent(ev))
	require.NoError(t, s.RecordProviderEvent(ProviderEvent{
		EventID:      "ev-2",
		Model:        "glm",
		InputTokens:  100,
		OutputTokens: 50,
		Raw:          []byte(`{}`),
	}))

	report, err := s.ReconReport(time.Now().Add(-time.Hour))
	require.NoError(t, err)

	row, ok := report["glm"]
	require.True(t, ok)
	require.EqualValues(t, 750, row.MeteredTokens)
	require.EqualValues(t, 750, row.ProviderTokens)
	require.EqualValues(t, 0, row.DeltaTokens)

	// A report window in the future is empty.
	report, err = s.ReconReport(time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Empty(t, report)
}

// TestLateReleaseKeepsOtherReservations checks that the usage report of a
// request whose reservation already aged out cannot free the reservation of
// a different, live request.
func TestLateReleaseKeepsOtherReservations(t *testing.T) {
	s := newTestStore(t)

	_, err := s.Book("token", "glm", 1000, 1500)
	require.NoError(t, err)

	// Request A reserves 900, then its report is lost and the reservation
	// ages out.
	_, _, err = s.Authorize("token", 900)
	require.NoError(t, err)
	s.mtx.Lock()
	s.reserved["token"][0].at = time.Now().Add(
		-DefaultReservationTTL - time.Minute,
	)
	s.mtx.Unlock()
	_, _, err = s.Authorize("token", 0)
	require.NoError(t, err)

	// Request B reserves 500 while A is gone.
	auth, _, err := s.Authorize("token", 500)
	require.NoError(t, err)
	require.True(t, auth.Admitted)

	// A's report finally arrives and releases its 900. That must not
	// free B's 500, which the old oldest-first release would have done
	// after clamping.
	_, _, err = s.Debit("token", 10, 900)
	require.NoError(t, err)

	// 1000 minus the 10 tokens A actually used, minus B's 500 still held.
	auth, _, err = s.Authorize("token", 0)
	require.NoError(t, err)
	require.EqualValues(t, 490, auth.Available)
}
