package indicator

import (
	"regexp"
	"strings"
	"testing"
)

func TestControllerPresets(t *testing.T) {
	id := regexp.MustCompile("^(auto|job|msg)-[a-z0-9-]+$")
	rgb := regexp.MustCompile("^[0-9A-F]{6}$")
	for name, p := range catalog {
		if !id.MatchString(name) || p.Source != name || len(name) > 31 || p.Priority < 1 || p.Priority >= 200 || p.Label == "" || p.Rhythm() == "" {
			t.Errorf("bad preset %+v", p)
		}
		for _, c := range p.Colors() {
			if !rgb.MatchString(c) {
				t.Errorf("bad RGB %s", name)
			}
		}
		if (p.Effect == "gradient") != (len(p.Colors()) > 1) || p.Duration < 0 || p.Duration > 0 && p.Duration < 100 {
			t.Errorf("bad preset %+v", p)
		}
	}
	seen := map[string]bool{}
	for _, g := range operations {
		for _, op := range strings.Fields(g.actions) {
			if seen[op] {
				t.Errorf("duplicate %s", op)
			}
			seen[op] = true
			for _, prefix := range []string{"job-", "msg-success-", "msg-error-"} {
				if _, ok := Find(prefix + op); !ok {
					t.Error(prefix + op)
				}
			}
		}
	}
	t.Logf("%d operations, %d controller sources", len(seen), len(catalog))
}
