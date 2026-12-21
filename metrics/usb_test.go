package metrics

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadOverCurrent(t *testing.T) {
	root := t.TempDir()
	put := func(rel, v string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, ok := ReadOverCurrent(root); ok {
		t.Fatal("no ports: not ok")
	}
	put("1-0:1.0/usb1-port1/over_current_count", "0\n")
	put("1-0:1.0/usb1-port2/over_current_count", "385\n")
	put("1-2:1.0/1-2-port3/over_current_count", "12\n")
	put("1-2:1.0/1-2-port4/over_current_count", "garbage\n")
	put("1-2/product", "hub\n")
	got, ports, ok := ReadOverCurrent(root)
	if !ok || got != 397 || ports != 3 {
		t.Fatalf("got %d over %d ports ok=%v", got, ports, ok)
	}
}
