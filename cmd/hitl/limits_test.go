package main

import "testing"

func TestParseLimitsSet(t *testing.T) {
	r, err := parseLimitsSet("max=6, esp32c6=4,esp32p4-c6=2,led-mapper-pi=0")
	if err != nil || r.MaxConcurrent == nil || *r.MaxConcurrent != 6 || r.PerClass["esp32c6"] != 4 || r.PerClass["esp32p4-c6"] != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	if v, ok := r.PerClass["led-mapper-pi"]; !ok || v != 0 {
		t.Fatal("0 must be sent (it removes the cap)")
	}
	if r, _ := parseLimitsSet("esp32c6=3"); r.MaxConcurrent != nil {
		t.Fatal("no max given must leave the host cap alone")
	}
	for _, bad := range []string{"max", "max=-1", "x=y"} {
		if _, err := parseLimitsSet(bad); err == nil {
			t.Fatalf("%q should fail", bad)
		}
	}
}
