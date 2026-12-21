package fetch

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eleksbai/pipevine/internal/cache"
)

// TestBodyComplete 覆盖「EOF 算不算拿到完整对象」的四种定界组合：
// 长度对得上、长度对不上、chunked 自带终止块、什么定界证据都没有。
func TestBodyComplete(t *testing.T) {
	cases := []struct {
		name    string
		resp    *http.Response
		written int64
		wantErr bool
	}{
		{"length matched", &http.Response{ContentLength: 10}, 10, false},
		{"length not matched", &http.Response{ContentLength: 10}, 6, true},
		{"chunked without length", &http.Response{ContentLength: -1, TransferEncoding: []string{"chunked"}}, 6, false},
		{"no framing at all", &http.Response{ContentLength: -1}, 6, true},
	}
	for _, c := range cases {
		err := bodyComplete(c.resp, c.written)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr = %v", c.name, err, c.wantErr)
		}
	}
}

// TestUnverifiableBodyIsNotCached 走一遍真实链路：上游用「关连接定界」发半截正文，
// 读侧要拿到错误，磁盘上既不能有缓存对象也不能有临时文件残留。
// 这条用例挂掉就意味着线上进了一条永久脏数据——不可变键命中后不再回源。
func TestUnverifiableBodyIsNotCached(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("无法接管连接")
			return
		}
		conn, bw, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		// HTTP/1.0 且不发 Content-Length：客户端只能把「连接被关」当成正文结束。
		bw.WriteString("HTTP/1.0 200 OK\r\nContent-Type: application/octet-stream\r\n\r\npartial")
		_ = bw.Flush()
		conn.Close()
	}))
	defer srv.Close()

	store, err := cache.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	alias, err := store.Alias("apt", "fake", 0)
	if err != nil {
		t.Fatal(err)
	}
	dl := New(context.Background(), 0, nil)

	key := "pool/trunc.deb"
	d, err := dl.Fetch(context.Background(), alias, Request{
		Key: key,
		Source: func(ctx context.Context) (*http.Response, string, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			if err != nil {
				return nil, "", err
			}
			resp, err := srv.Client().Do(req)
			return resp, srv.URL, err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Release()

	if _, err := io.ReadAll(d.Reader()); err == nil {
		t.Fatal("无定界证据的正文被当成读取成功")
	} else if !strings.Contains(err.Error(), "no end marker") {
		// 报的是传输层错误就说明这条用例没在测新判据，换个假上游就会漏过去。
		t.Errorf("失败原因 = %v，期望是定界不可信", err)
	}
	if f, _, err := alias.Open(key); err != nil {
		t.Fatal(err)
	} else if f != nil {
		f.Close()
		t.Errorf("截断对象不应落盘，却发现 %s", filepath.Join(alias.Dir(), key))
	}
	entries, err := os.ReadDir(filepath.Join(alias.Dir(), "_tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("失败后应清掉临时文件，_tmp 还剩 %d 项", len(entries))
	}
}
