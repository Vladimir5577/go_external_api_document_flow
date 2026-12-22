// Package freepbx реализует read-only интеграцию со статистикой звонков FreePBX
// (GraphQL CDR API с scope gql:cdr:read) и скачивание WAV-записей через UCP
// выделенного пользователя crm-recordings.
package freepbx

import (
	"log/slog"
	"time"

	"go_external_api_document_flow/internal/dto"
	"go_external_api_document_flow/internal/middleware"

	"github.com/go-chi/chi/v5"
)

type Module struct {
	h       *Handler
	timeout time.Duration
}

// New инициализирует модуль FreePBX из переменных окружения.
// Если переменные не заданы, сервис продолжает работать штатно, а ручки /freepbx/*
// возвращают 503.
func New(loc *time.Location) *Module {
	cfg := loadConfig(loc)

	var (
		store *DayStore
		audio AudioDownloader
	)

	if cfg.cdrConfigured() || cfg.ucpConfigured() {
		transport, err := newHTTPTransport(cfg)
		if err != nil {
			slog.Error("Не удалось инициализировать TLS-транспорт FreePBX — модуль будет недоступен", "error", err)
			return &Module{h: NewHandler(cfg, nil, nil), timeout: cfg.RequestTimeout}
		}

		if cfg.cdrConfigured() {
			client := NewClient(cfg, transport)
			store = NewDayStore(client, cfg)
		} else {
			slog.Warn("FREEPBX_BASE_URL / FREEPBX_CLIENT_ID / FREEPBX_CLIENT_SECRET не заданы — отчёты и распечатки FreePBX будут отвечать 503")
		}

		if cfg.ucpConfigured() {
			audio = NewUCPClient(cfg, transport)
		} else {
			slog.Warn("FREEPBX_UCP_USERNAME / FREEPBX_UCP_PASSWORD не заданы — скачивание аудио FreePBX будет отвечать 503")
		}
	} else {
		slog.Warn("Переменные FREEPBX_* не заданы — модуль FreePBX будет отвечать 503")
	}

	return &Module{
		h:       NewHandler(cfg, store, audio),
		timeout: cfg.RequestTimeout,
	}
}

// NewWithDeps создаёт модуль с подменёнными зависимостями (для тестов).
func NewWithDeps(cfg Config, store *DayStore, audio AudioDownloader) *Module {
	return &Module{
		h:       NewHandler(cfg, store, audio),
		timeout: cfg.RequestTimeout,
	}
}

func (m *Module) Name() string {
	return "freepbx"
}

func (m *Module) RequestTimeout() time.Duration {
	return m.timeout
}

func (m *Module) Mount(r chi.Router) {
	r.Route(dto.APIPrefix+"/freepbx", func(r chi.Router) {
		r.Use(middleware.RequireRole("ROLE_CITIZEN_APPEAL"))

		r.Get("/departments", m.h.Departments())
		r.Get("/report", m.h.Report())
		r.Get("/records", m.h.Records())
		r.Get("/records/{uniqueid}/audio", m.h.Audio())
	})
}
