package main

import (
	"testing"

	"github.com/fughilli/hitl-reserve/catalog"
)

func resolve(t *testing.T, js string) *catalog.Resolved {
	t.Helper()
	c, err := catalog.Parse([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// --check-catalog fails on a discovery config the daemon would refuse at start.
func TestCheckResolvedDiscovery(t *testing.T) {
	good := resolve(t, `{"discovery":{"enabled":true,"glob":"/x","key":"port"}}`)
	if err := checkResolved(good); err != nil {
		t.Errorf("valid discovery rejected: %v", err)
	}
	bad := resolve(t, `{"discovery":{"enabled":true,"glob":"/x","key":"location"}}`)
	if err := checkResolved(bad); err == nil {
		t.Error("invalid discovery key accepted")
	}
}
