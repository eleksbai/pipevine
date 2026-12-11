package httpx

import "testing"

// TestTerminalState 钉住终态判定的优先级与每个分支：状态码 ≥400 先归类，
// 其次客户端断开，最后才落到缓存判定。500 的两行是刻意的——上游 500 原样透出
// 时不能算成本地读盘失败，否则日志与监控会把源站故障指向自己。
func TestTerminalState(t *testing.T) {
	cases := []struct {
		name     string
		judge    string
		status   int
		upCode   int
		upFailed string
		broken   bool
		canceled bool
		want     string
	}{
		{"upstream 502 echoed", "miss", 502, 502, "", false, false, "upstream_error"},
		{"upstream 500 echoed", "miss", 500, 500, "", false, false, "upstream_error"},
		{"local read failure", "hit", 500, 0, "", false, false, "local_error"},
		{"object not found", "miss", 404, 404, "", false, false, "not_found"},
		{"method not allowed", "", 405, 0, "", false, false, "bad_request"},
		{"client left mid-transfer", "miss", 200, 200, "", false, true, "client_abort"},
		{"hit confirmed unmodified", "hit", 200, 304, "", false, false, "hit_revalidated"},
		{"upstream broke after headers", "miss", 200, 0, "refused", false, false, "upstream_error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := terminalState(c.judge, c.status, c.upCode, c.upFailed, c.broken, c.canceled)
			if got != c.want {
				t.Errorf("terminalState(%q, %d, %d, %q, %v, %v) = %q，期望 %q",
					c.judge, c.status, c.upCode, c.upFailed, c.broken, c.canceled, got, c.want)
			}
		})
	}
}
