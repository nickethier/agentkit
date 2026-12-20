package catalog

import (
	"reflect"
	"testing"
)

func TestTokenize(t *testing.T) {
	cases := map[string][]string{
		"observability_generatePromGraph": {"observability", "generate", "prom", "graph"},
		"HTTPServer-v2api":                {"http", "server", "v", "2", "api"},
		"Fetch the logs for a pod":        {"fetch", "logs", "pod"},
		"k8s.pods/list":                   {"k", "8", "s", "pods", "list"},
		"   ":                             nil,
		"ÜberTool":                        {"über", "tool"},
	}
	for in, want := range cases {
		if got := tokenize(in); !reflect.DeepEqual(got, want) {
			t.Errorf("tokenize(%q) = %q, want %q", in, got, want)
		}
	}
}
