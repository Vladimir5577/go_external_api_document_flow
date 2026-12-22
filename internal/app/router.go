package app

import (
	"net/http"
	"time"

	"go_external_api_document_flow/internal/middleware"
	"go_external_api_document_flow/internal/modules"

	"github.com/go-chi/chi/v5"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
)

const defaultRequestTimeout = 60 * time.Second

type timeoutModule interface {
	RequestTimeout() time.Duration
}

func setupRouter(apiModules []modules.Module, authMw *middleware.AuthMiddleware) *chi.Mux {
	r := chi.NewRouter()

	r.Use(middleware.RequestLogger())
	r.Use(chiMiddleware.Recoverer)

	// public API group
	r.With(chiMiddleware.Timeout(defaultRequestTimeout)).Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status": "ok", "service": "external-api"}`))
	})

	// protected API group
	r.Group(func(r chi.Router) {
		r.Use(authMw.Handler)

		for _, m := range apiModules {
			// 60 секунд по умолчанию (стриминг вложений и резюме); модуль может задать свой таймаут (например, 120s для 1С).
			timeout := defaultRequestTimeout
			if tm, ok := m.(timeoutModule); ok && tm.RequestTimeout() > 0 {
				timeout = tm.RequestTimeout()
			}

			r.Group(func(r chi.Router) {
				if timeout > defaultRequestTimeout {
					r.Use(extendWriteDeadline(timeout))
				}
				r.Use(chiMiddleware.Timeout(timeout))
				m.Mount(r)
			})
		}
	})

	return r
}

func extendWriteDeadline(timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			_ = rc.SetWriteDeadline(time.Now().Add(timeout + 5*time.Second))
			next.ServeHTTP(w, r)
		})
	}
}
