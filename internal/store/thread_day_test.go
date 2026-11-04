package store

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestThreadDayBoundariesPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "thread.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Make the timestamp index prefer the opposite ID order to each query.
	if _, err := s.db.Exec(`DROP INDEX idx_thread_timestamp; CREATE INDEX idx_thread_timestamp ON thread_entries(timestamp ASC, id DESC)`); err != nil {
		t.Fatal(err)
	}
	leap := time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		at   time.Time
	}{
		{"before", leap.Add(-time.Nanosecond)},
		{"first", leap},
		{"same-a", leap.Add(time.Hour + 1)},
		{"same-b", leap.Add(time.Hour + 1)},
		{"same-c", leap.Add(time.Hour + 999999999)},
		{"last", leap.AddDate(0, 0, 1).Add(-time.Nanosecond)},
		{"after", leap.AddDate(0, 0, 1)},
	}
	for _, tc := range cases {
		e := &ThreadEntry{WingID: "test", Summary: tc.name}
		if err := s.AppendThreadAt(e, tc.at); err != nil {
			t.Fatal(err)
		}
	}
	check := func(t *testing.T) {
		// The calendar components select a UTC day, even if the supplied instant
		// belongs to another day in UTC.
		date := time.Date(2024, 2, 29, 23, 30, 0, 0, time.FixedZone("west", -8*60*60))
		entries, err := s.ListThreadByDate(date)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(entries))
		for _, e := range entries {
			got = append(got, e.Summary)
		}
		want := []string{"first", "same-a", "same-b", "same-c", "last"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("date summaries = %v, want %v", got, want)
		}
		recent, err := s.ListRecentThread(5)
		if err != nil {
			t.Fatal(err)
		}
		got = got[:0]
		for _, e := range recent {
			got = append(got, e.Summary)
		}
		want = []string{"after", "last", "same-c", "same-b", "same-a"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("recent summaries = %v, want %v", got, want)
		}
		if len(entries) == 5 {
			if !entries[1].Timestamp.Equal(leap.Add(time.Hour)) || !entries[2].Timestamp.Equal(leap.Add(time.Hour)) {
				t.Errorf("same-second stored times = %v, %v, want %v", entries[1].Timestamp, entries[2].Timestamp, leap.Add(time.Hour))
			}
			if !entries[4].Timestamp.Equal(leap.AddDate(0, 0, 1).Add(-time.Second)) {
				t.Errorf("last stored time = %v", entries[4].Timestamp)
			}
		}
	}
	t.Run("before_reopen", check)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t.Run("after_reopen", check)
}
