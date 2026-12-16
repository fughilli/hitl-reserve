package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"time"

	"github.com/fughilli/hitl-reserve/engine"
)

const scheduleLogMax = 8 << 20

// runScheduleLog appends the plan as one JSON line to path every interval, for a
// log shipper (the Loki option of the schedule view; the other option reads GET
// /schedule directly). The file is rotated to path.1 once it passes 8 MiB.
func runScheduleLog(ctx context.Context, mgr *engine.Manager, path string, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := appendScheduleLine(mgr, path); err != nil {
			log.Printf("schedule-log: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func appendScheduleLine(mgr *engine.Manager, path string) error {
	if fi, err := os.Stat(path); err == nil && fi.Size() > scheduleLogMax {
		_ = os.Rename(path, path+".1")
	}
	b, err := json.Marshal(mgr.Schedule())
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}
