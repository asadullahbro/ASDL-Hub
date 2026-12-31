package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNodeRemove(t *testing.T) {
	for name, tc := range map[string]struct {
		online, keepAgent bool
		answer            map[string]any
		query, want       string
	}{
		"uninstalled": {online: true, answer: map[string]any{"uninstalled": true}, query: "uninstall=true", want: "uninstalled its agent"},
		"no answer":   {online: true, answer: map[string]any{"uninstalled": false, "uninstall_note": "The agent didn't answer."}, query: "uninstall=true", want: "The agent didn't answer."},
		"keep agent":  {online: true, keepAgent: true, answer: map[string]any{"uninstalled": false, "uninstall_note": "Still there."}, want: "Still there."},
		"offline":     {answer: map[string]any{"uninstalled": false, "uninstall_note": "Still there."}, want: "Still there."},
		"older Hub":   {online: true, answer: map[string]any{"removed": "laptop"}, query: "uninstall=true", want: "sudo asdl-agent uninstall"},
	} {
		t.Run(name, func(t *testing.T) {
			query := "not sent"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					query = r.URL.RawQuery
					json.NewEncoder(w).Encode(tc.answer)
					return
				}
				json.NewEncoder(w).Encode([]map[string]any{{"id": "n1", "hostname": "laptop", "online": tc.online}})
			}))
			defer srv.Close()
			t.Setenv("ASDL_HUB_URL", srv.URL)
			t.Setenv("ASDL_HUB_TOKEN", "t")
			c, _ := newClient()
			var out bytes.Buffer
			if err := (&env{out: &out}).removeNode(c, "laptop", true, tc.keepAgent); err != nil {
				t.Fatal(err)
			}
			if query != tc.query || !strings.Contains(out.String(), tc.want) {
				t.Errorf("query %q, output %q", query, out.String())
			}
		})
	}
}
