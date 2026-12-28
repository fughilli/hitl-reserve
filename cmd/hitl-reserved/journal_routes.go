package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// GET /journal serves the daemon's own reservation lifecycle lines (reserve, active,
// release) from the host's journal, as `journalctl -o short-iso` prints them. The
// capacity recommender replays them; without this it needed a root login on every rig.
// Nothing else from the journal is served, and the request only chooses the days.

const (
	journalDefaultDays = 8
	journalMaxDays     = 14
	journalMaxBytes    = 32 << 20 // 8 days on a busy rig are about 2 MB
	journalTimeout     = 10 * time.Minute
)

// The timestamp, host and identifier are the journal's own, so a line another program
// wrote, or one that merely quotes such a line, does not match.
var journalLine = regexp.MustCompile(
	`^\S+ \S+ hitl-reserved\[\d+\]: \d{4}/\d\d/\d\d \d\d:\d\d:\d\d (reserve: id=|reconcile: id=\S+ .*\bactive |release: id=)`)

// journalReader starts reading the last days of the daemon's journal.
type journalReader func(ctx context.Context, days int, out io.Writer) error

// readJournal runs at the lowest priority: 8 days of journal keep one core of a rig busy
// for a minute or more, and the tests on it come first.
func readJournal(ctx context.Context, days int, out io.Writer) error {
	cmd := exec.CommandContext(ctx, "nice", "-n", "19", "journalctl", "-t", "hitl-reserved",
		"--since", fmt.Sprintf("-%dd", days), "--no-pager", "-q", "-o", "short-iso")
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("journalctl: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return nil
}

// lifecycleLines copies the lifecycle lines of in to out, up to max bytes.
func lifecycleLines(in io.Reader, out *bytes.Buffer, max int) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		if !journalLine.Match(sc.Bytes()) {
			continue
		}
		if out.Len()+len(sc.Bytes())+1 > max {
			return fmt.Errorf("more than %d bytes: ask for fewer days", max)
		}
		out.Write(sc.Bytes())
		out.WriteByte('\n')
	}
	return sc.Err()
}

func journalRoutes(mux *http.ServeMux, read journalReader) {
	var busy sync.Mutex // one read at a time: it costs the rig CPU and disk
	mux.HandleFunc("GET /journal", func(w http.ResponseWriter, r *http.Request) {
		days := journalDefaultDays
		q, badQuery := url.ParseQuery(r.URL.RawQuery)
		if s := q.Get("days"); s != "" || badQuery != nil {
			n, err := strconv.Atoi(s)
			if badQuery != nil || err != nil || n < 1 || n > journalMaxDays {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("days must be 1..%d", journalMaxDays))
				return
			}
			days = n
		}
		if !busy.TryLock() {
			writeErr(w, http.StatusTooManyRequests, "another journal read is running")
			return
		}
		defer busy.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), journalTimeout)
		defer cancel()

		// Everything is read before the first byte is sent, so a failure is an error
		// status and never a short answer that looks complete.
		pr, pw := io.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			pw.CloseWithError(read(ctx, days, pw))
		}()
		var body bytes.Buffer
		err := lifecycleLines(pr, &body, journalMaxBytes)
		cancel()
		pr.CloseWithError(errors.New("reader gone"))
		<-done
		if err != nil {
			log.Printf("journal: %v", err)
			writeErr(w, http.StatusServiceUnavailable, "could not read the journal: "+err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(body.Len()))
		_, _ = w.Write(body.Bytes())
	})
}
