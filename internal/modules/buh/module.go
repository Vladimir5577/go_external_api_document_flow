// Package buh проксирует запросы к API бухгалтерии 1С (HTTP Basic).
//
// Все секреты (BUH_API_URL, BUH_API_USER, BUH_API_PASSWORD) хранятся только в
// этом сервисе. Доступ открыт только ROLE_ADMIN (по JWT через authMw).
package buh

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"go_external_api_document_flow/internal/config"
	"go_external_api_document_flow/internal/dto"
	"go_external_api_document_flow/internal/middleware"
	"go_external_api_document_flow/internal/platform/httpx"

	"github.com/go-chi/chi/v5"
)

const maxUpstreamBodyBytes = 128 << 20

const unconfiguredMessage = "Подключение к API бухгалтерии не настроено (проверьте BUH_API_URL, BUH_API_USER, BUH_API_PASSWORD)."

type Module struct {
	baseURL  string
	user     string
	password string
	http     *http.Client
}

func New(cfg config.BuhConfig) *Module {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}

	return &Module{
		baseURL:  strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/"),
		user:     strings.TrimSpace(cfg.User),
		password: cfg.Password,
		http:     &http.Client{Timeout: timeout},
	}
}

func (m *Module) Name() string {
	return "buh"
}

func (m *Module) RequestTimeout() time.Duration {
	return m.http.Timeout
}

func (m *Module) Mount(r chi.Router) {
	r.Route(dto.APIPrefix+"/buh", func(r chi.Router) {
		r.Use(middleware.RequireRole("ROLE_ADMIN"))

		r.Get("/ping", m.proxy(http.MethodGet, "/ping"))
		r.Get("/organizations", m.proxy(http.MethodGet, "/organizations"))
		r.Get("/accounts", m.proxy(http.MethodGet, "/accounts"))
		r.Post("/turnovers", m.proxy(http.MethodPost, "/turnovers"))
		r.Post("/finance-summary", m.handleFinanceSummary)
		r.Post("/mechanics-summary", m.handleMechanicsSummary)
	})
}

func (m *Module) isConfigured() bool {
	return m.baseURL != "" && m.user != "" && m.password != ""
}

func (m *Module) proxy(method, upstreamPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !m.isConfigured() {
			httpx.WriteError(w, http.StatusServiceUnavailable, unconfiguredMessage)
			return
		}

		var bodyReader io.Reader
		if method == http.MethodPost {
			payload, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "Не удалось прочитать тело запроса.")
				return
			}
			bodyReader = bytes.NewReader(payload)
		}

		req, err := http.NewRequestWithContext(r.Context(), method, m.baseURL+upstreamPath, bodyReader)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Не удалось сформировать запрос к API бухгалтерии.")
			return
		}

		req.SetBasicAuth(m.user, m.password)
		req.Header.Set("Accept", "application/json")
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := m.http.Do(req)
		if err != nil {
			httpx.WriteError(w, http.StatusBadGateway, "Не удалось подключиться к API бухгалтерии: "+err.Error())
			return
		}
		defer resp.Body.Close()

		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBodyBytes))
		if err != nil {
			httpx.WriteError(w, http.StatusBadGateway, "Ошибка чтения ответа API бухгалтерии.")
			return
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			message := formatUpstreamError(resp.StatusCode, raw)
			outStatus := http.StatusBadGateway
			if resp.StatusCode == http.StatusBadRequest {
				outStatus = http.StatusBadRequest
			}
			httpx.WriteError(w, outStatus, message)
			return
		}

		contentType := resp.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/json; charset=utf-8"
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
	}
}

func formatUpstreamError(statusCode int, raw []byte) string {
	var parsed struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &parsed)
	remote := strings.TrimSpace(parsed.Error)

	switch statusCode {
	case http.StatusUnauthorized:
		return "Ошибка авторизации в API бухгалтерии (неверный логин или пароль)."
	case http.StatusBadRequest:
		if remote != "" {
			return "Некорректный запрос к API бухгалтерии: " + remote
		}
		return "Некорректный запрос к API бухгалтерии."
	default:
		if remote != "" {
			return fmt.Sprintf("Ошибка API бухгалтерии (код %d): %s", statusCode, remote)
		}
		return fmt.Sprintf("API бухгалтерии вернуло ошибку (код %d).", statusCode)
	}
}
