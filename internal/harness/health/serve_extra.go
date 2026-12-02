package health

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// ServeExtra 在管理面上追加 extra 的路由（如记忆写入口）。
//
// 与 Serve 分开而不改它的签名：`/status` 的只读契约由 Handler 单独保证，
// 追加路由不该让那条契约的实现跟着动。只允许回环，与 Serve 同一口径。
func ServeExtra(ctx context.Context, addr string, s *State, extra http.Handler) error {
	if !IsLoopback(addr) {
		return errors.New("health: 管理面只允许回环地址")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/", Handler(s))
	if extra != nil {
		mux.Handle("/memory/", extra)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
