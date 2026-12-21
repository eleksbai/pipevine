// config 一组端点：读当前生效那份、读出厂那份、整份覆写并立即生效。
//
// 无鉴权（见 AGENTS.md「四、不设安全边界」），因此读写都封顶 1 MiB。
// 无 If-Match、无 etag：两个人同时编辑后保存的赢，退路是同目录那份 config.json.bak。
package admin

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/eleksbai/pipevine/internal/config"
	"github.com/eleksbai/pipevine/internal/httpx"
)

// maxConfigBytes 是请求体的封顶：正常配置只有几 KB。
const maxConfigBytes = 1 << 20

// ConfigDoc 是一份配置文件的内容。Content 是文本而非 []byte：
// 后者会被 JSON 编成 base64，页面还得解码，而这份文件本来就是文本。
type ConfigDoc struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// ConfigSave 是一次保存的结果：写到了哪、生效几个挂载点、回源代理是什么（脱敏）。
type ConfigSave struct {
	Path   string `json:"path"`
	Mounts int    `json:"mounts"`
	Proxy  string `json:"proxy"`
}

// serveConfig 分发 /admin/config：GET 取生效那份，PUT 整份覆写。
func (h *Handler) serveConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		doc, err := h.src.ReadConfig()
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, "config read failed: %v", err)
			return
		}
		writeJSON(w, r, doc)
	case http.MethodPut:
		h.serveConfigPut(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT")
		httpx.Error(w, http.StatusMethodNotAllowed, "config accepts GET / PUT")
	}
}

// serveConfigPut 收下整份配置交给 server。
// 400 = 校验被拒绝（磁盘一个字节都没动，响应体是全部原因）；500 = 写盘或生效失败。
func (h *Handler) serveConfigPut(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	var put struct {
		Content string `json:"content"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxConfigBytes))
	if err := dec.Decode(&put); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpx.Error(w, http.StatusRequestEntityTooLarge, "config body exceeds %d bytes", maxConfigBytes)
			return
		}
		httpx.Error(w, http.StatusBadRequest, "invalid JSON body: %v", err)
		return
	}

	res, err := h.src.SaveConfig([]byte(put.Content))
	if err != nil {
		// 「已写盘但没生效」那一支的原因来自构建路由表（磁盘 / 权限），不是 *config.ConfigError，
		// 因此按错误类型分流不会把写失败误报成校验失败。
		var rejected *config.ConfigError
		if errors.As(err, &rejected) {
			httpx.Error(w, http.StatusBadRequest, "config rejected:\n%v", rejected)
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, r, res)
}

// serveConfigDefault 返回镜像里那份出厂配置，供设置面板的「加载默认配置」。
func (h *Handler) serveConfigDefault(w http.ResponseWriter, r *http.Request) {
	if !allowGet(w, r) {
		return
	}
	doc, err := h.src.ReadFactoryConfig()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, r, doc)
}
