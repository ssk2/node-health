package stub

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandler(t *testing.T) {
	h := Handler("csp-mock")
	for path, want := range map[string]int{"/healthz": 200, "/readyz": 200, "/": 200, "/nope": 404} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("GET %s = %d, want %d", path, rec.Code, want)
		}
	}
}

func TestOneShot(t *testing.T) {
	cases := []struct {
		args []string
		code int
		want string
	}{
		{nil, 0, "not implemented yet"},
		{[]string{"--version"}, 0, "nhctl " + Version},
		{[]string{"--help"}, 0, "Flags:"},
		{[]string{"--bogus"}, 2, "bogus"},
	}
	for _, c := range cases {
		var out bytes.Buffer
		if code := OneShot("nhctl", "operator CLI", c.args, &out); code != c.code {
			t.Errorf("%v: exit %d, want %d", c.args, code, c.code)
		}
		if !strings.Contains(out.String(), c.want) {
			t.Errorf("%v: output %q lacks %q", c.args, out.String(), c.want)
		}
	}
}

func TestServiceVersionFlag(t *testing.T) {
	if code := Service("csp-mock", ":0", []string{"--version"}); code != 0 {
		t.Errorf("exit %d", code)
	}
	if code := Service("csp-mock", ":0", []string{"--bogus"}); code != 2 {
		t.Errorf("exit %d", code)
	}
}
