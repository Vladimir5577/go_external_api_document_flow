package freepbx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go_external_api_document_flow/internal/platform/httpx"

	"github.com/go-chi/chi/v5"
)

const maxRequestedNumbers = 100

var (
	safeNumberRe   = regexp.MustCompile(`^[0-9A-Za-z_-]{1,32}$`)
	safeUniqueIDRe = regexp.MustCompile(`^[0-9]+[._][0-9]+$`)
)

type Handler struct {
	cfg      Config
	store    *DayStore
	audio    AudioDownloader
	deptByID map[string]string
}

func NewHandler(cfg Config, store *DayStore, audio AudioDownloader) *Handler {
	deptMap := make(map[string]string, len(cfg.Departments))
	for _, d := range cfg.Departments {
		deptMap[d.Code] = d.Name
	}
	return &Handler{
		cfg:      cfg,
		store:    store,
		audio:    audio,
		deptByID: deptMap,
	}
}

// Departments отдаёт справочник подразделений.
func (h *Handler) Departments() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items := make([]Department, len(h.cfg.Departments))
		copy(items, h.cfg.Departments)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"items": items,
		})
	}
}

// Report отдаёт сводный отчёт по звонкам за период dateFrom..dateTo.
func (h *Handler) Report() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.store == nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "Интеграция с FreePBX не настроена")
			return
		}

		q := r.URL.Query()
		dateFrom := strings.TrimSpace(q.Get("dateFrom"))
		dateTo := strings.TrimSpace(q.Get("dateTo"))
		if dateFrom == "" || dateTo == "" {
			httpx.WriteError(w, http.StatusBadRequest, "Параметры dateFrom и dateTo обязательны (формат YYYY-MM-DD)")
			return
		}

		fromTime, err := parseISODate(dateFrom)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "Некорректная дата в dateFrom (ожидается YYYY-MM-DD)")
			return
		}
		toTime, err := parseISODate(dateTo)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "Некорректная дата в dateTo (ожидается YYYY-MM-DD)")
			return
		}
		if toTime.Before(fromTime) {
			httpx.WriteError(w, http.StatusBadRequest, "dateFrom не может быть позже dateTo")
			return
		}

		allDates := enumerateDates(fromTime, toTime)
		if len(allDates) > h.cfg.MaxRangeDays {
			httpx.WriteError(w, http.StatusBadRequest,
				fmt.Sprintf("Максимальный период отчёта — %d дн.", h.cfg.MaxRangeDays))
			return
		}

		targets, err := h.parseTargetDepartments(q["numbers"])
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}

		format := strings.ToLower(strings.TrimSpace(q.Get("format")))
		if format == "" {
			format = "json"
		}
		if format != "json" && format != "text" {
			httpx.WriteError(w, http.StatusBadRequest, "Недопустимый format (допустимы: json, text)")
			return
		}

		includeDaily := parseBoolQuery(q.Get("includeDaily"))
		refresh := parseBoolQuery(q.Get("refresh"))

		// За будущие дни в FreePBX не ходим (удобно, когда на фронте выбирают «Текущую неделю» пн–вс).
		today := h.store.Today()
		fetchDates := make([]string, 0, len(allDates))
		for _, d := range allDates {
			if d <= today {
				fetchDates = append(fetchDates, d)
			}
		}

		dayAggs, allCached, err := h.fetchDaysAgg(r.Context(), fetchDates, refresh)
		if err != nil {
			h.writeUpstreamError(w, err, "Не удалось получить статистику звонков из FreePBX")
			return
		}

		now := h.store.nowFn().In(h.cfg.Location)
		report := BuildReport(dateFrom, dateTo, allDates, dayAggs, targets, includeDaily, allCached, now)

		if format == "text" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(report.FormattedText))
			return
		}

		httpx.WriteJSON(w, http.StatusOK, report)
	}
}

// Records отдаёт распечатку звонков строго за 1 день по одному номеру dst.
func (h *Handler) Records() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.store == nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "Интеграция с FreePBX не настроена")
			return
		}

		q := r.URL.Query()
		dateStr := strings.TrimSpace(q.Get("date"))
		if dateStr == "" {
			httpx.WriteError(w, http.StatusBadRequest, "Параметр date обязателен (формат YYYY-MM-DD)")
			return
		}
		if _, err := parseISODate(dateStr); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "Некорректная дата в date (ожидается YYYY-MM-DD)")
			return
		}

		number := strings.TrimSpace(q.Get("number"))
		if number == "" {
			httpx.WriteError(w, http.StatusBadRequest, "Параметр number обязателен")
			return
		}
		if !safeNumberRe.MatchString(number) {
			httpx.WriteError(w, http.StatusBadRequest, "Некорректный формат параметра number")
			return
		}

		groupBy := strings.ToLower(strings.TrimSpace(q.Get("groupBy")))
		if groupBy != "" && groupBy != "caller" {
			httpx.WriteError(w, http.StatusBadRequest, "Недопустимый groupBy (допустимо: caller)")
			return
		}

		format := strings.ToLower(strings.TrimSpace(q.Get("format")))
		if format == "" {
			format = "json"
		}
		if format != "json" && format != "csv" {
			httpx.WriteError(w, http.StatusBadRequest, "Недопустимый format (допустимы: json, csv)")
			return
		}

		dispositions := parseDispositions(q["disposition"])
		srcFilter := strings.TrimSpace(q.Get("src"))
		refresh := parseBoolQuery(q.Get("refresh"))

		var (
			raw    []CDRRecord
			cached bool
			err    error
		)
		if dateStr <= h.store.Today() {
			raw, cached, err = h.store.GetDayRaw(r.Context(), dateStr, refresh)
			if err != nil {
				h.writeUpstreamError(w, err, "Не удалось получить распечатку звонков из FreePBX")
				return
			}
		} else {
			cached = true
		}

		resp := BuildRecords(dateStr, number, h.deptByID[number], raw, RecordsFilter{
			Dispositions: dispositions,
			SrcContains:  srcFilter,
			GroupBy:      groupBy,
			MaxRecords:   maxRecordsResponse,
		}, cached)

		if format == "csv" {
			csvBytes := FormatRecordsCSV(resp)
			filename := fmt.Sprintf("calls-%s-%s.csv", number, dateStr)
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
			w.Header().Set("Content-Length", strconv.Itoa(len(csvBytes)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(csvBytes)
			return
		}

		httpx.WriteJSON(w, http.StatusOK, resp)
	}
}

// Audio стримит WAV-запись разговора из FreePBX UCP.
func (h *Handler) Audio() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.audio == nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "Скачивание аудиозаписей FreePBX не настроено")
			return
		}

		uniqueID := strings.TrimSpace(chi.URLParam(r, "uniqueid"))
		if !safeUniqueIDRe.MatchString(uniqueID) {
			httpx.WriteError(w, http.StatusBadRequest, "Некорректный uniqueid записи")
			return
		}

		ext := strings.TrimSpace(r.URL.Query().Get("ext"))
		if ext == "" || !safeNumberRe.MatchString(ext) {
			httpx.WriteError(w, http.StatusBadRequest, "Параметр ext обязателен и должен быть корректным внутренним номером")
			return
		}

		stream, err := h.audio.DownloadAudio(r.Context(), uniqueID, ext)
		if err != nil {
			h.writeAudioError(w, err, ext)
			return
		}
		defer stream.Body.Close()

		disposition := "inline"
		if httpx.DownloadParam(r) != nil {
			disposition = "attachment"
		}

		w.Header().Set("Content-Type", stream.ContentType)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"`, disposition, stream.Filename))
		w.Header().Set("Cache-Control", "private, max-age=300")
		if stream.ContentLength >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(stream.ContentLength, 10))
		}
		w.WriteHeader(http.StatusOK)

		if _, err := io.Copy(w, stream.Body); err != nil {
			slog.Warn("Прервана передача аудиозаписи FreePBX", "uniqueid", uniqueID, "ext", ext, "error", err)
		}
	}
}

func (h *Handler) fetchDaysAgg(ctx context.Context, dates []string, refresh bool) (map[string]*DayAgg, bool, error) {
	result := make(map[string]*DayAgg, len(dates))
	if len(dates) == 0 {
		return result, true, nil
	}

	var (
		mu        sync.Mutex
		wg        sync.WaitGroup
		allCached = true
		firstErr  error
	)

	workers := h.cfg.MaxConcurrent
	if workers <= 0 {
		workers = defaultMaxConcurrent
	}
	if workers > len(dates) {
		workers = len(dates)
	}

	jobs := make(chan string, len(dates))
	for _, d := range dates {
		jobs <- d
	}
	close(jobs)

	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for date := range jobs {
				if fetchCtx.Err() != nil {
					return
				}
				agg, cached, err := h.store.GetDayAgg(fetchCtx, date, refresh)
				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					mu.Unlock()
					return
				}
				result[date] = agg
				if !cached {
					allCached = false
				}
				mu.Unlock()
			}
		}()
	}

	wg.Wait()
	if firstErr != nil {
		return nil, false, firstErr
	}
	return result, allCached, nil
}

func (h *Handler) parseTargetDepartments(rawParams []string) ([]Department, error) {
	if len(rawParams) == 0 {
		out := make([]Department, len(h.cfg.Departments))
		copy(out, h.cfg.Departments)
		return out, nil
	}

	var (
		targets []Department
		seen    = make(map[string]struct{})
	)
	for _, param := range rawParams {
		for _, part := range strings.Split(param, ",") {
			code := strings.TrimSpace(part)
			if code == "" {
				continue
			}
			if !safeNumberRe.MatchString(code) {
				return nil, fmt.Errorf("некорректный номер в параметре numbers: %q", code)
			}
			if _, dup := seen[code]; dup {
				continue
			}
			seen[code] = struct{}{}
			targets = append(targets, Department{
				Code: code,
				Name: h.deptByID[code],
			})
			if len(targets) > maxRequestedNumbers {
				return nil, fmt.Errorf("слишком много номеров в numbers (максимум %d)", maxRequestedNumbers)
			}
		}
	}

	if len(targets) == 0 {
		out := make([]Department, len(h.cfg.Departments))
		copy(out, h.cfg.Departments)
		return out, nil
	}
	return targets, nil
}

func (h *Handler) writeUpstreamError(w http.ResponseWriter, err error, prefix string) {
	slog.Error(prefix, "error", err)
	switch {
	case errors.Is(err, ErrNotConfigured):
		httpx.WriteError(w, http.StatusServiceUnavailable, "Интеграция с FreePBX не настроена")
	case errors.Is(err, ErrUpstreamTimeout):
		httpx.WriteError(w, http.StatusGatewayTimeout, prefix+" (превышено время ожидания)")
	default:
		httpx.WriteError(w, http.StatusBadGateway, prefix)
	}
}

func (h *Handler) writeAudioError(w http.ResponseWriter, err error, ext string) {
	switch {
	case errors.Is(err, ErrNotConfigured):
		httpx.WriteError(w, http.StatusServiceUnavailable, "Скачивание аудиозаписей FreePBX не настроено")
	case errors.Is(err, ErrForbidden):
		httpx.WriteError(w, http.StatusForbidden, fmt.Sprintf("Нет доступа к записям номера %s", ext))
	case errors.Is(err, ErrNotFound):
		httpx.WriteError(w, http.StatusNotFound, "Аудиозапись не найдена")
	case errors.Is(err, ErrUpstreamTimeout):
		slog.Error("Таймаут скачивания аудиозаписи FreePBX", "ext", ext, "error", err)
		httpx.WriteError(w, http.StatusGatewayTimeout, "Превышено время ожидания при загрузке аудиозаписи")
	default:
		slog.Error("Ошибка скачивания аудиозаписи FreePBX", "ext", ext, "error", err)
		httpx.WriteError(w, http.StatusBadGateway, "Не удалось загрузить аудиозапись из FreePBX")
	}
}

func parseISODate(raw string) (time.Time, error) {
	if !isoDateRe.MatchString(raw) {
		return time.Time{}, errors.New("invalid date")
	}
	return time.Parse("2006-01-02", raw)
}

func enumerateDates(from, to time.Time) []string {
	var dates []string
	for cur := from; !cur.After(to); cur = cur.AddDate(0, 0, 1) {
		dates = append(dates, cur.Format("2006-01-02"))
	}
	return dates
}

func parseBoolQuery(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func parseDispositions(rawParams []string) map[string]struct{} {
	if len(rawParams) == 0 {
		return nil
	}
	out := make(map[string]struct{})
	for _, param := range rawParams {
		for _, part := range strings.Split(param, ",") {
			norm := strings.ToUpper(strings.TrimSpace(part))
			if norm == "" {
				continue
			}
			// Поддерживаем NO_ANSWER как удобный алиас без пробела для "NO ANSWER".
			if norm == "NO_ANSWER" {
				norm = DispositionNoAnswer
			}
			out[norm] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
