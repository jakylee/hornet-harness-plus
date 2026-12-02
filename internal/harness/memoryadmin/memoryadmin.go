// Package memoryadmin 是记忆的**写入口**：挂在管理面（回环）上的两个 POST。
//
// 为什么需要它：阶段 3 只接了召回一半，生产库里没有一条 `Write` 调用点——
// 「记忆只被读、不被写」等于配了记忆却永远空着。写不能塞进 `/status`（那条契约是只读），
// 所以单开一个前缀，由装配层与 health 一起挂到同一个 mux 上。
//
// 约束（全部 fail-closed，任何一条不满足都拒绝而不是降级）：
//   - 只接受 POST；其它方法 405；
//   - 必须带 `X-Memory-Reason`：写入没有理由是审计上无法解释的事件；
//   - body ≤ 64 KiB；
//   - 后端错误原样返回 500，不吞成 200（写没成功就不能说成功）。
package memoryadmin

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// Writer 是记忆写入面依赖的最小接口（由 memrecall.Bridge 实现）。
type Writer interface {
	Write(userID, key string, body []byte, reason string, ttl time.Duration) (string, error)
	Forget(userID, reason string, keys []string) (int, error)
}

// MaxBody 是单次写入的正文上限。
const MaxBody = 64 << 10

// Handler 返回挂在 `/memory/` 下的处理器。
func Handler(w Writer) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/memory/write", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			rw.Header().Set("Allow", "POST")
			http.Error(rw, "只接受 POST", http.StatusMethodNotAllowed)
			return
		}
		reason := strings.TrimSpace(r.Header.Get("X-Memory-Reason"))
		if reason == "" {
			http.Error(rw, "缺少 X-Memory-Reason", http.StatusBadRequest)
			return
		}
		var req struct {
			UserID string `json:"user_id"`
			Key    string `json:"key"`
			Body   string `json:"body"`
			TTLMS  int64  `json:"ttl_ms"`
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
		if err != nil || len(body) > MaxBody {
			http.Error(rw, "正文过大或不可读", http.StatusRequestEntityTooLarge)
			return
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(rw, "请求体不是合法 JSON", http.StatusBadRequest)
			return
		}
		digest, werr := w.Write(req.UserID, req.Key, []byte(req.Body), reason, time.Duration(req.TTLMS)*time.Millisecond)
		if werr != nil {
			http.Error(rw, werr.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(rw, map[string]any{"digest": digest})
	})
	mux.HandleFunc("/memory/forget", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			rw.Header().Set("Allow", "POST")
			http.Error(rw, "只接受 POST", http.StatusMethodNotAllowed)
			return
		}
		reason := strings.TrimSpace(r.Header.Get("X-Memory-Reason"))
		if reason == "" {
			http.Error(rw, "缺少 X-Memory-Reason", http.StatusBadRequest)
			return
		}
		var req struct {
			UserID string   `json:"user_id"`
			Keys   []string `json:"keys"`
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
		if err != nil || len(body) > MaxBody {
			http.Error(rw, "正文过大或不可读", http.StatusRequestEntityTooLarge)
			return
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(rw, "请求体不是合法 JSON", http.StatusBadRequest)
			return
		}
		n, ferr := w.Forget(req.UserID, reason, req.Keys)
		if ferr != nil {
			http.Error(rw, ferr.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(rw, map[string]any{"forgotten": n})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
