package catalog

import (
	"reflect"
	"testing"
)

const validYAML = `version: 1
entries:
  - id: base
    name: Base
    toolchains: []
    image: img:main
    egress: []
  - id: java21-maven3
    name: Java 21 + Maven 3
    toolchains: [java-21, maven-3]
    image: img:java21-maven3
    egress: ["repo.maven.apache.org:443"]
`

func TestParseValid(t *testing.T) {
	c, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(c.Entries))
	}
	e, ok := c.Lookup("java21-maven3")
	if !ok || !reflect.DeepEqual(e.Egress, []string{"repo.maven.apache.org:443"}) {
		t.Fatalf("lookup = %+v, %v", e, ok)
	}
	if _, ok := c.Lookup("nope"); ok {
		t.Fatal("unexpected hit")
	}
}

func TestParseRejects(t *testing.T) {
	entry := func(id, image, egress string) string {
		return "version: 1\nentries:\n  - id: " + id + "\n    name: n\n    image: " + image + "\n    egress: " + egress + "\n"
	}
	cases := map[string]string{
		"unknown field":  "version: 1\nbogus: x\nentries: []\n",
		"version 2":      "version: 2\nentries: []\n",
		"duplicate id":   "version: 1\nentries:\n  - {id: a, name: n, image: i, egress: []}\n  - {id: a, name: n, image: i, egress: []}\n",
		"uppercase id":   entry("Java", "i", "[]"),
		"empty image":    entry("a", `""`, "[]"),
		"invalid image":  entry("a", `"Bad Image"`, "[]"),
		"option image":   entry("a", `"--privileged"`, "[]"),
		"egress no port": entry("a", "i", "[maven]"),
		"egress port 0":  entry("a", "i", "['h:0']"),
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestEmbeddedCatalogParses(t *testing.T) {
	c, err := Parse(embedded)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Lookup("base"); !ok {
		t.Fatal("embedded catalog lacks base")
	}
}
