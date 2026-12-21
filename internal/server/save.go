// 配置文件的读写接口，供监控页的设置面板调用。
//
// 整份覆写，无乐观锁：两个人同时编辑，后保存的赢，唯一退路是同目录那份 config.json.bak。
// 写之前先按解析器校验，不过则一个字节都不动——磁盘上的那份永远是通过校验的内容或被拒绝的旧内容。
package server

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/eleksbai/pipevine/internal/admin"
	"github.com/eleksbai/pipevine/internal/config"
)

// maxConfigBytes 是配置读写的封顶：正常配置只有几 KB，而这是个无鉴权接口。
const maxConfigBytes = 1 << 20

// ReadConfig 返回当前生效那份配置的原始字节，实现 admin.Source。
//
// 给生效那份而不是磁盘那份：表单必须从一个已通过校验的基线开始，
// 被拒绝的坏内容它的原文与原因已在 overview.config.last_error 与 config.inuse.json 里。
func (s *Server) ReadConfig() (admin.ConfigDoc, error) {
	l := s.loaded.Load()
	if l == nil {
		return admin.ConfigDoc{}, fmt.Errorf("no config in use")
	}
	return admin.ConfigDoc{Path: s.cfgPath, Content: string(l.raw)}, nil
}

// ReadFactoryConfig 返回镜像里那份出厂配置，实现 admin.Source。
// 路径忽略 flag 与环境变量，因此运维把运行文件挂到别处时出厂那份仍找得回来。
func (s *Server) ReadFactoryConfig() (admin.ConfigDoc, error) {
	path := config.FactoryConfigPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return admin.ConfigDoc{}, fmt.Errorf("read factory config file %s: %w", path, err)
	}
	return admin.ConfigDoc{Path: path, Content: string(raw)}, nil
}

// SaveConfig 校验 raw 并整份覆写配置文件，成功后立即生效，实现 admin.Source。
//
// 全程持 reloadMu：写盘与生效之间不能插入轮询或 SIGHUP，否则「保存的那份」与「最终生效的那份」
// 可能不是同一份内容。保存后轮询会再读到这份内容，与 loaded.raw 相同 → 空转两次 read，
// 因此不去碰 Poller 的字段（那是轮询 goroutine 私有且无锁的）。
func (s *Server) SaveConfig(raw []byte) (admin.ConfigSave, error) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	if len(raw) == 0 {
		return admin.ConfigSave{}, fmt.Errorf("config is empty")
	}
	if len(raw) > maxConfigBytes {
		return admin.ConfigSave{}, fmt.Errorf("config exceeds %d bytes", maxConfigBytes)
	}

	f, err := config.ParseFile(s.cfgPath, raw)
	if err != nil {
		return admin.ConfigSave{}, err
	}
	s.cfg.FillMountDefaults(f.Mounts)

	if err := s.writeConfig(raw); err != nil {
		return admin.ConfigSave{}, err
	}
	if err := s.reloadLocked(raw); err != nil {
		return admin.ConfigSave{}, fmt.Errorf("config saved to %s but not applied: %w", s.cfgPath, err)
	}
	return admin.ConfigSave{
		Path:   s.cfgPath,
		Mounts: len(f.Mounts),
		Proxy:  config.ProxyDisplay(f.Proxy),
	}, nil
}

// writeConfig 原子替换配置文件：同目录临时文件 → 写 → fsync → rename 覆盖 → 目录 fsync。
// 同目录是硬要求：跨目录 rename 不原子，overlayfs 上还会直接失败。
// 任一步失败原样返回错误，临时文件尽力删掉，不留半成品。
func (s *Server) writeConfig(raw []byte) error {
	if err := s.backupConfig(); err != nil {
		return err
	}

	tmp := s.cfgPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("open %s: %w", tmp, err)
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("sync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, s.cfgPath); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("replace %s: %w", s.cfgPath, err)
	}

	dir, err := os.Open(filepath.Dir(s.cfgPath))
	if err != nil {
		return fmt.Errorf("open directory %s: %w", filepath.Dir(s.cfgPath), err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync directory %s: %w", filepath.Dir(s.cfgPath), err)
	}
	return nil
}

// backupConfig 把即将被替换的旧内容存成 <配置文件>.bak，只留一版（覆盖写）。
//
// 旧文件本来不存在时没有可备份的东西，跳过备份继续写：否则「先删掉 config.json 再想保存」
// 会变成自锁死路——文件不存在 → 备份失败 → 永远写不回去。
func (s *Server) backupConfig() error {
	old, err := os.ReadFile(s.cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s for backup: %w", s.cfgPath, err)
	}
	name := s.cfgPath + ".bak"
	if err := os.WriteFile(name, old, 0o644); err != nil {
		return fmt.Errorf("write backup %s: %w", name, err)
	}
	return nil
}
