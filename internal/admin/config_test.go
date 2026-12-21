package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eleksbai/pipevine/internal/config"
)

// 配置端点的四条对外契约：读生效那份、写成功回结果、写被拒回全部原因、方法不对回 405。
// 写盘本身（校验不过则磁盘不动）由 internal/server 的用例保证，这里只管 HTTP 层。
func TestConfigReadWrite(t *testing.T) {
	inUse := ConfigDoc{Path: "/data/conf/config.json", Content: `{"routes":{"mounts":[]}}`}
	factory := ConfigDoc{Path: "config.json", Content: `{"routes":{"mounts":[]}}`}

	t.Run("GET returns the in-use document", func(t *testing.T) {
		h := New(fakeSource{doc: inUse, factory: factory})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/config", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var got ConfigDoc
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got != inUse {
			t.Errorf("doc = %+v, want the in-use one %+v", got, inUse)
		}
	})

	t.Run("PUT reports what took effect", func(t *testing.T) {
		want := ConfigSave{Path: inUse.Path, Mounts: 6, Proxy: "http://127.0.0.1:7897"}
		h := New(fakeSource{doc: inUse, save: want})
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPut, "/admin/config",
			strings.NewReader(`{"content":"{\"routes\":{\"mounts\":[]}}"}`))
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var got ConfigSave
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("save result = %+v, want %+v", got, want)
		}
	})

	t.Run("PUT rejected lists every issue", func(t *testing.T) {
		rejected := &config.ConfigError{List: []config.Issue{
			{Source: "config.json", Pointer: "routes.mounts[0].mount", Msg: "duplicate mount"},
			{Source: "config.json", Pointer: "proxy", Msg: "unsupported proxy scheme \"socks5\""},
		}}
		h := New(fakeSource{doc: inUse, saveErr: rejected})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/config", strings.NewReader(`{"content":"{}"}`)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, want := range []string{"config rejected", "routes.mounts[0].mount", "proxy"} {
			if !strings.Contains(body, want) {
				t.Errorf("body missing %q:\n%s", want, body)
			}
		}
	})

	t.Run("wrong method on the config endpoint", func(t *testing.T) {
		h := New(fakeSource{doc: inUse, factory: factory})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/config", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405; body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Allow"); !strings.Contains(got, "PUT") {
			t.Errorf("Allow = %q, want it to advertise PUT", got)
		}
	})

	t.Run("factory document", func(t *testing.T) {
		h := New(fakeSource{doc: inUse, factory: factory})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/config/default", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var got ConfigDoc
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got != factory {
			t.Errorf("factory doc = %+v, want %+v", got, factory)
		}
	})
}
