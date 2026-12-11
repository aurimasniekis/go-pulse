package oauth

import (
	"encoding/json"
	"strings"
	"testing"
)

// A stored empty allowlist (no tools) must reach the API as [] and stay apart from an absent one (every tool).
func TestRequestToolsEmptyIsNotAbsent(t *testing.T) {
	for _, c := range []struct {
		tools []string
		want  string
	}{{nil, ""}, {[]string{}, `"tools":[]`}, {[]string{"whoami"}, `"tools":["whoami"]`}} {
		v := Request{}
		v.Tools = c.tools
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if c.want == "" && strings.Contains(string(b), "tools") {
			t.Errorf("nil allowlist is reported: %s", b)
		}
		if c.want != "" && !strings.Contains(string(b), c.want) {
			t.Errorf("%v: %s", c.tools, b)
		}
	}
}
