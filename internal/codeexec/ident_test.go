package codeexec

import (
	"strings"
	"testing"

	"github.com/nickethier/agentkit/core"
)

func TestJSIdent(t *testing.T) {
	cases := map[string]string{
		"read":                    "read",
		"mcp__dev-radius__search": "mcp__dev_radius__search",
		"a.b c/d":                 "a_b_c_d",
		"$ok_1":                   "$ok_1",
		"123_report":              "_123_report",
		"9":                       "_9",
		"é":                       "_",
		"":                        "_",
	}
	for name, want := range cases {
		if got := jsIdent(name); got != want {
			t.Errorf("jsIdent(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestBindToolsKeepsOrder(t *testing.T) {
	b := bind(t, rawTool{}, plainTool())
	if len(b) != 2 || b[0].id != "echo_args" || b[1].id != "plain" {
		t.Fatalf("bound = %+v", b)
	}
}

func TestBindToolsRejectsCollision(t *testing.T) {
	a := namedTool{name: "a-b"}
	b := namedTool{name: "a.b"}
	_, err := bindTools([]core.Tool{a, b})
	if err == nil || !strings.Contains(err.Error(), `"a-b" and "a.b" both map to identifier "a_b"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestBindToolsRejectsDuplicateName(t *testing.T) {
	_, err := bindTools([]core.Tool{plainTool(), plainTool()})
	if err == nil || !strings.Contains(err.Error(), `"plain" and "plain"`) {
		t.Fatalf("err = %v", err)
	}
}
