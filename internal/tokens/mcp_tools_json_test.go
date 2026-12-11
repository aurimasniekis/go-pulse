package tokens

import (
	"encoding/json"
	"strings"
	"testing"
)

// A stored empty allowlist (no tools) must reach the API as [] and stay apart from an absent one (every tool).
func TestTokenToolsEmptyIsNotAbsent(t *testing.T) {
	for _, c := range []struct {
		tools []string
		want  string
	}{{nil, ""}, {[]string{}, `"mcp_tools":[]`}, {[]string{"whoami"}, `"mcp_tools":["whoami"]`}} {
		v := Token{}
		v.MCPTools = c.tools
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if c.want == "" && strings.Contains(string(b), "mcp_tools") {
			t.Errorf("nil allowlist is reported: %s", b)
		}
		if c.want != "" && !strings.Contains(string(b), c.want) {
			t.Errorf("%v: %s", c.tools, b)
		}
	}
}
