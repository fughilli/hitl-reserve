package catalog

import (
	"reflect"
	"strings"
	"testing"
)

const domainCatalog = `{
  "resource_types": {"esp32c6": {"kind": "usb", "capabilities": ["flash"]}},
  "domains": {
    "site:lab":   {"kind": "site"},
    "ap:{host}":  {"kind": "rf", "parent": "site:lab"},
    "rfmatrix:x": {"kind": "rf-conducted", "parent": "ap:{host}", "paths": {"a/b": {"atten_db": [0, 90]}}}
  },
  "default_domains": ["ap:{host}"],
  "scarce_caps": {"flash": false},
  "components": [{"name": "c-0", "type": "esp32c6"}, {"name": "c-1", "type": "esp32c6"}],
  "units": [
    {"name": "u-0", "components": ["c-0"], "domains": ["rfmatrix:x"]},
    {"name": "u-1", "components": ["c-1"]}
  ]
}`

func TestDomainsResolvePassThrough(t *testing.T) {
	c, err := Parse([]byte(domainCatalog))
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Resolve(factories())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Domains) != 3 || res.Domains["rfmatrix:x"].Parent != "ap:{host}" {
		t.Fatalf("domains not passed through unexpanded: %+v", res.Domains)
	}
	if !reflect.DeepEqual(res.DefaultDomains, []string{"ap:{host}"}) {
		t.Fatalf("default domains = %v", res.DefaultDomains)
	}
	if res.ScarceCaps["flash"] != false || len(res.ScarceCaps) != 1 {
		t.Fatalf("scarce overrides = %v", res.ScarceCaps)
	}
	if !reflect.DeepEqual(res.Units[0].Domains, []string{"rfmatrix:x"}) || res.Units[1].Domains != nil {
		t.Fatalf("unit domains = %v / %v", res.Units[0].Domains, res.Units[1].Domains)
	}
}

func TestDomainsRejectBadReferences(t *testing.T) {
	cases := map[string]string{
		"unit refers to unknown domain": strings.Replace(domainCatalog, `"domains": ["rfmatrix:x"]`, `"domains": ["nope"]`, 1),
		"unknown default domain":        strings.Replace(domainCatalog, `"default_domains": ["ap:{host}"]`, `"default_domains": ["ap:rig-9"]`, 1),
		"unknown parent":                strings.Replace(domainCatalog, `"parent": "site:lab"`, `"parent": "site:moon"`, 1),
		"missing kind":                  strings.Replace(domainCatalog, `{"kind": "site"}`, `{}`, 1),
	}
	for name, js := range cases {
		c, err := Parse([]byte(js))
		if err != nil {
			t.Fatalf("%s: parse: %v", name, err)
		}
		if _, err := c.Resolve(factories()); err == nil {
			t.Errorf("%s: want a resolve error", name)
		}
	}
}

func TestNoDomainsIsUnchanged(t *testing.T) {
	c, err := Parse([]byte(example))
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Resolve(factories())
	if err != nil {
		t.Fatal(err)
	}
	if res.Domains != nil || res.DefaultDomains != nil {
		t.Fatalf("a catalog without domains grew some: %+v %v", res.Domains, res.DefaultDomains)
	}
	for _, u := range res.Units {
		if u.Domains != nil {
			t.Fatalf("unit %s has domains %v", u.Name, u.Domains)
		}
	}
}
