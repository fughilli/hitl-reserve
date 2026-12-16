package main

import (
	"reflect"
	"testing"
)

func TestDomainDefaults(t *testing.T) {
	cat := []string{"ap:{host}"}
	if got := domainDefaults("", cat); !reflect.DeepEqual(got, cat) {
		t.Fatalf("empty flag should keep the catalog defaults, got %v", got)
	}
	if got := domainDefaults(" ap:rig-4 , rack:b ,", cat); !reflect.DeepEqual(got, []string{"ap:rig-4", "rack:b"}) {
		t.Fatalf("flag parse = %v", got)
	}
}
