package server

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/eleksbai/pipevine/internal/config"
)

const twoMountsProxy = `{"routes":{"mounts":[
	{"protocol":"pip","mount":"/pip/good/","upstreams":[{"name":"a","url":"https://a.example/"}]},
	{"protocol":"apt","mount":"/apt/good/","upstreams":[{"name":"b","url":"http://b.example/"}]}
]},"proxy":"http://127.0.0.1:7897"}`

// 保存的两条硬契约：校验不过则磁盘一个字节没动；校验通过则整份覆写 + 立即生效 + 留一版备份。
func TestSaveConfig(t *testing.T) {
	t.Run("rejected content does not touch the disk", func(t *testing.T) {
		s := newTestServer(t, oneMount)
		t.Chdir(t.TempDir()) // 拒绝证据 config.inuse.json 落进程目录，别写进仓库

		before, err := os.ReadFile(s.cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SaveConfig([]byte(badConfig)); err == nil {
			t.Fatal("invalid config saved")
		} else {
			var rejected *config.ConfigError
			if !errors.As(err, &rejected) {
				t.Errorf("error = %v, want the located validation failure", err)
			}
		}
		after, err := os.ReadFile(s.cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("file changed on a rejected save:\n%s", after)
		}
		if _, err := os.Stat(s.cfgPath + ".bak"); !os.IsNotExist(err) {
			t.Error("backup written for a save that never wrote")
		}
		if got := len(s.Mounts()); got != 1 {
			t.Errorf("mounts = %d, want the old table still serving", got)
		}
	})

	t.Run("accepted content is written and applied", func(t *testing.T) {
		s := newTestServer(t, oneMount)
		t.Chdir(t.TempDir())

		res, err := s.SaveConfig([]byte(twoMountsProxy))
		if err != nil {
			t.Fatalf("valid config rejected: %v", err)
		}
		if res.Path != s.cfgPath || res.Mounts != 2 || res.Proxy != "http://127.0.0.1:7897" {
			t.Errorf("result = %+v, want the path, 2 mounts and the new proxy", res)
		}
		onDisk, err := os.ReadFile(s.cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(onDisk) != twoMountsProxy {
			t.Errorf("file content is not what was saved:\n%s", onDisk)
		}
		bak, err := os.ReadFile(s.cfgPath + ".bak")
		if err != nil {
			t.Fatalf("backup: %v", err)
		}
		if string(bak) != oneMount {
			t.Errorf("backup = %s, want the previous version %s", bak, oneMount)
		}
		if _, err := os.Stat(s.cfgPath + ".tmp"); !os.IsNotExist(err) {
			t.Error("temporary file left behind")
		}
		if got := len(s.Mounts()); got != 2 {
			t.Errorf("mounts = %d, want the saved table applied at once", got)
		}
		if got := s.ConfigState().Proxy; got != "http://127.0.0.1:7897" {
			t.Errorf("status proxy = %q, want the new one", got)
		}
	})
}
