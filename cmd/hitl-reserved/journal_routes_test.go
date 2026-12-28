package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const journalSample = `2026-12-28T10:00:00+00:00 rig hitl-reserved[7]: 2026/12/28 10:00:00 reserve: id=063c4b9421eb6100 owner="a b" class=dev unit="" type="esp32c6" caps=[] queued
2026-12-28T10:00:01+00:00 rig hitl-reserved[7]: 2026/12/28 10:00:01 GET /status (2ms)
2026-12-28T10:00:02+00:00 rig hitl-reserved[7]: 2026/12/28 10:00:02 reconcile: id=063c4b9421eb6100 class=dev active units=[c6-1 c6-2] endpoint=rig:2222 (waited 2s)
2026-12-28T10:00:03+00:00 rig hitl-reserved[7]: 2026/12/28 10:00:03 reconcile: start environment 063c4b9421eb6100: boom
2026-12-28T10:00:04+00:00 rig hitl-reserved[7]: 2026/12/28 10:00:04 wifi: password quoting " release: id=1 "
2026-12-28T10:00:05+00:00 rig sshd[9]: 2026/12/28 10:00:05 release: id=1 reason="x" wasActive=true
2026-12-28T10:00:06+00:00 rig hitl-reserved[7]: 2026/12/28 10:00:06 release: id=063c4b9421eb6100 class=dev reason="released by holder" wasActive=true
`

func getJournal(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w.Code, w.Body.String()
}

func TestJournalServesOnlyLifecycleLines(t *testing.T) {
	var days []int
	mux := http.NewServeMux()
	journalRoutes(mux, func(_ context.Context, d int, out io.Writer) error {
		days = append(days, d)
		_, err := io.WriteString(out, journalSample)
		return err
	})
	all := strings.SplitAfter(journalSample, "\n")
	want := all[0] + all[2] + all[6]
	if code, body := getJournal(t, mux, "/journal"); code != 200 || body != want {
		t.Fatalf("code %d, body:\n%s\nwant:\n%s", code, body, want)
	}
	if code, _ := getJournal(t, mux, "/journal?days=3"); code != 200 {
		t.Fatalf("days=3: code %d", code)
	}
	if len(days) != 2 || days[0] != journalDefaultDays || days[1] != 3 {
		t.Fatalf("days read: %v", days)
	}
	for _, bad := range []string{"0", "15", "-1", "8d;id", "x"} {
		if code, _ := getJournal(t, mux, "/journal?days="+bad); code != http.StatusBadRequest {
			t.Errorf("days=%s: code %d, want 400", bad, code)
		}
	}
	if len(days) != 2 {
		t.Fatalf("a refused request read the journal: %v", days)
	}
}

// A read that fails half way must not look like a complete, short answer.
func TestJournalFailureIsAnError(t *testing.T) {
	mux := http.NewServeMux()
	journalRoutes(mux, func(_ context.Context, _ int, out io.Writer) error {
		_, _ = io.WriteString(out, journalSample)
		return errors.New("disk gone")
	})
	code, body := getJournal(t, mux, "/journal")
	if code != http.StatusServiceUnavailable || strings.Contains(body, "063c4b9421eb6100") {
		t.Fatalf("code %d, body %s", code, body)
	}
}

func TestJournalOneReadAtATime(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	journalRoutes(mux, func(context.Context, int, io.Writer) error {
		close(started)
		<-finish
		return nil
	})
	first := make(chan int)
	go func() {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/journal", nil))
		first <- w.Code
	}()
	<-started
	if code, _ := getJournal(t, mux, "/journal"); code != http.StatusTooManyRequests {
		t.Errorf("second read: code %d, want 429", code)
	}
	close(finish)
	if code := <-first; code != 200 {
		t.Errorf("first read: code %d", code)
	}
}
