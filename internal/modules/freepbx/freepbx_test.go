package freepbx

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

func TestFormatDuration(t *testing.T) {
	cases := []struct {
		sec  int
		want string
	}{
		{-5, "00:00"},
		{0, "00:00"},
		{242, "04:02"},
		{3803, "63:23"},
		{71654, "1194:14"},
	}
	for _, tc := range cases {
		if got := FormatDuration(tc.sec); got != tc.want {
			t.Errorf("FormatDuration(%d) = %q, want %q", tc.sec, got, tc.want)
		}
	}
}

func TestBuildReportAndTextFormat(t *testing.T) {
	loc := time.FixedZone("MSK", 3*3600)
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, loc)

	day1 := AggregateDay("2026-10-26", []CDRRecord{
		{ID: "1", Dst: "100", Duration: 100, Disposition: "ANSWERED"},
		{ID: "2", Dst: "100", Duration: 50, Disposition: "NO ANSWER"},
		{ID: "3", Dst: "100", Duration: 20, Disposition: "BUSY"},
		{ID: "4", Dst: "099", Duration: 65, Disposition: "ANSWERED"},
		{ID: "5", Dst: "251", Duration: 200, Disposition: "ANSWERED"},
		// vms251 (голосовая почта) не должен попадать в 251
		{ID: "6", Dst: "vms251", Duration: 64, Disposition: "ANSWERED"},
		{ID: "7", Dst: "851", Duration: 3166, Disposition: "ANSWERED"},
	}, now)

	day2 := AggregateDay("2026-10-27", []CDRRecord{
		{ID: "8", Dst: "100", Duration: 30, Disposition: "ANSWERED"},
		{ID: "9", Dst: "100", Duration: 40, Disposition: "ANSWERED"},
		{ID: "10", Dst: "100", Duration: 15, Disposition: "NO ANSWER"},
		{ID: "11", Dst: "100", Duration: 10, Disposition: "NO ANSWER"},
	}, now)

	targets := []Department{
		{Code: "100", Name: "Отдел обращений"},
		{Code: "099", Name: "Абонентский отдел"},
		{Code: "251", Name: "Макеевский филиал"},
		{Code: "851", Name: "Ясиноватая"},
	}

	report := BuildReport(
		"2026-10-26", "2026-10-27",
		[]string{"2026-10-26", "2026-10-27"},
		map[string]*DayAgg{"2026-10-26": day1, "2026-10-27": day2},
		targets,
		true,
		false,
		now,
	)

	if report.Meta.TotalCDRFetched != 11 {
		t.Fatalf("TotalCDRFetched = %d, want 11", report.Meta.TotalCDRFetched)
	}
	if len(report.Departments) != 4 {
		t.Fatalf("len(Departments) = %d, want 4", len(report.Departments))
	}

	// Отдел обращений (100): день1 (3: 1 ans, 1 noans, 1 busy; 170s), день2 (4: 2 ans, 2 noans; 95s)
	d100 := report.Departments[0]
	if d100.Total.Count != 7 || d100.Total.MaxPerDay != 4 || d100.Total.DurationSec != 265 || d100.Total.DurationFormatted != "04:25" {
		t.Errorf("100 total = %+v", d100.Total)
	}
	if d100.Answered.Count != 3 || d100.Answered.MaxPerDay != 2 || d100.Answered.DurationSec != 170 {
		t.Errorf("100 answered = %+v", d100.Answered)
	}
	if d100.NoAnswer.Count != 3 || d100.NoAnswer.MaxPerDay != 2 || d100.NoAnswer.DurationSec != 75 {
		t.Errorf("100 noAnswer = %+v", d100.NoAnswer)
	}
	if d100.ByDisposition["BUSY"] != 1 {
		t.Errorf("100 BUSY = %d, want 1", d100.ByDisposition["BUSY"])
	}
	if len(d100.Daily) != 2 || d100.Daily[0].Total != 3 || d100.Daily[1].Total != 4 {
		t.Errorf("100 daily = %+v", d100.Daily)
	}

	// Ведущий ноль у "099" сохранён
	d099 := report.Departments[1]
	if d099.Code != "099" || d099.Total.Count != 1 {
		t.Errorf("099 = %+v", d099)
	}

	// vms251 не попал в 251
	d251 := report.Departments[2]
	if d251.Total.Count != 1 || d251.Total.DurationSec != 200 {
		t.Errorf("251 = %+v (vms251 не должен учитываться)", d251)
	}

	// Ясиноватая: Без ответа: 0
	if !strings.Contains(report.FormattedText, "Статистика с 26.10.2026 по 27.10.2026") {
		t.Errorf("неверный заголовок текста:\n%s", report.FormattedText)
	}
	if !strings.Contains(report.FormattedText, "Ясиноватая (851)\nВсего звонков: 1 / Максимально звонков: 1 / Суммарная продолжительность: 52:46\nОтвечено: 1 / Максимально звонков: 1 / Суммарная продолжительность: 52:46\nБез ответа: 0") {
		t.Errorf("неожиданный формат Ясиноватой:\n%s", report.FormattedText)
	}
}

func TestClientPaginationDedupAndTokenRefresh(t *testing.T) {
	var tokenCalls atomic.Int32
	var gqlCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case tokenPath:
			n := tokenCalls.Add(1)
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse form: %v", err)
			}
			if r.Form.Get("scope") != cdrScope {
				t.Errorf("scope = %q, want %q", r.Form.Get("scope"), cdrScope)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok-" + string(rune('0'+n)),
				"expires_in":   3600,
				"token_type":   "Bearer",
			})

		case graphqlPath:
			callNum := gqlCalls.Add(1)
			// Первый вызов на первой странице отдаём 401, чтобы проверить авто-обновление токена.
			if callNum == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer tok-2" {
				t.Errorf("Authorization = %q, want Bearer tok-2", r.Header.Get("Authorization"))
			}

			var req gqlRequest
			_ = json.NewDecoder(r.Body).Decode(&req)

			var batch []CDRRecord
			if strings.Contains(req.Query, "after: 0") {
				// Два плеча одного вызова с ОДИНАКОВЫМИ id и uniqueid, но разными sequence
				// — оба должны сохраниться!
				batch = []CDRRecord{
					{ID: "Y2RyOjEuMQ==", UniqueID: "1.1", Sequence: "100", CallDate: "2026-10-30 12:00:00", Dst: "151", Duration: 10, Disposition: "ANSWERED"},
					{ID: "Y2RyOjEuMQ==", UniqueID: "1.1", Sequence: "101", CallDate: "2026-10-30 12:00:05", Dst: "151", Duration: 20, Disposition: "BUSY"},
				}
			} else if strings.Contains(req.Query, "after: 2") {
				// Имитируем дубликат на стыке страниц (sequence=101) + новую запись (sequence=102)
				batch = []CDRRecord{
					{ID: "Y2RyOjEuMQ==", UniqueID: "1.1", Sequence: "101", CallDate: "2026-10-30 12:00:05", Dst: "151", Duration: 20, Disposition: "BUSY"},
					{ID: "Y2RyOjEuMw==", UniqueID: "1.3", Sequence: "102", CallDate: "2026-10-30 10:00:00", Dst: "151", Duration: 30, Disposition: "NO ANSWER"},
				}
			} else {
				batch = nil
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"fetchAllCdrs": map[string]any{
						"status":  true,
						"message": "ok",
						"cdrs":    batch,
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := Config{
		BaseURL:       srv.URL,
		ClientID:      "cid",
		ClientSecret:  "csec",
		PageSize:      2,
		MaxPages:      10,
		MaxConcurrent: 2,
	}
	client := NewClient(cfg, &http.Transport{})

	cdrs, err := client.FetchDayCDRs(context.Background(), "2026-10-30")
	if err != nil {
		t.Fatalf("FetchDayCDRs error: %v", err)
	}
	if len(cdrs) != 3 {
		t.Fatalf("len(cdrs) = %d, want 3 (дубликат a2 должен быть отфильтрован)", len(cdrs))
	}
	if tokenCalls.Load() != 2 {
		t.Errorf("tokenCalls = %d, want 2 (первичный + рефреш после 401)", tokenCalls.Load())
	}
}

func TestHTTPTransportWithCACert(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: srv.Certificate().Raw,
	})
	certPath := filepath.Join(t.TempDir(), "freepbx.crt")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	transport, err := newHTTPTransport(Config{
		CACertPath:            certPath,
		TLSInsecureSkipVerify: false,
	})
	if err != nil {
		t.Fatalf("newHTTPTransport: %v", err)
	}

	client := &http.Client{Transport: transport}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("TLS GET с CA-файлом не прошёл: %v", err)
	}
	resp.Body.Close()
}

type stubFetcher struct {
	mu    sync.Mutex
	calls map[string]int
	delay time.Duration
	err   error
	data  map[string][]CDRRecord
}

func (f *stubFetcher) FetchDayCDRs(ctx context.Context, date string) ([]CDRRecord, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	f.calls[date]++
	err := f.err
	rows := f.data[date]
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func TestDayStoreCacheAndSingleflight(t *testing.T) {
	loc := time.FixedZone("MSK", 3*3600)
	fetcher := &stubFetcher{
		calls: make(map[string]int),
		delay: 30 * time.Millisecond,
		data: map[string][]CDRRecord{
			"2026-10-26": {
				{ID: "1", UniqueID: "1.1", CallDate: "2026-10-26 10:00:00", Src: "+79491112233", Dst: "151", Duration: 60, Billsec: 55, Disposition: "ANSWERED"},
			},
		},
	}

	cfg := Config{
		Location:        loc,
		PastCacheTTL:    time.Hour,
		TodayCacheTTL:   time.Minute,
		MaxAggCacheDays: 10,
		MaxRawCacheDays: 5,
		RequestTimeout:  5 * time.Second,
	}
	store := NewDayStore(fetcher, cfg)
	store.nowFn = func() time.Time { return time.Date(2026, 10, 30, 12, 0, 0, 0, loc) }

	// 5 одновременных запросов за один день → ровно 1 выгрузка (singleflight)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			agg, _, err := store.GetDayAgg(context.Background(), "2026-10-26", false)
			if err != nil || agg == nil || agg.TotalCDRs != 1 {
				t.Errorf("GetDayAgg failed: agg=%+v err=%v", agg, err)
			}
		}()
	}
	wg.Wait()

	if fetcher.calls["2026-10-26"] != 1 {
		t.Fatalf("ожидался 1 вызов fetcher (singleflight), получено %d", fetcher.calls["2026-10-26"])
	}

	// После GetDayAgg кэш сырых записей для GetDayRaw уже прогрет
	raw, cached, err := store.GetDayRaw(context.Background(), "2026-10-26", false)
	if err != nil || !cached || len(raw) != 1 {
		t.Fatalf("GetDayRaw = (len=%d, cached=%v, err=%v), ожидалось из кэша", len(raw), cached, err)
	}
	if fetcher.calls["2026-10-26"] != 1 {
		t.Fatalf("GetDayRaw не должен был дергать fetcher повторно")
	}

	// Ошибки не кэшируются
	fetcher.err = ErrUpstreamUnavailable
	if _, _, err := store.GetDayAgg(context.Background(), "2026-10-27", false); !errors.Is(err, ErrUpstreamUnavailable) {
		t.Fatalf("ожидалась ErrUpstreamUnavailable, получено %v", err)
	}
	fetcher.err = nil
	if _, _, err := store.GetDayAgg(context.Background(), "2026-10-27", false); err != nil {
		t.Fatalf("после снятия ошибки повторный запрос должен пройти: %v", err)
	}
}

func TestUCPClientLoginReloginAndErrors(t *testing.T) {
	var loginCount atomic.Int32
	var forceExpired atomic.Bool
	wavPayload := append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), make([]byte, 32)...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ucpIndexPath:
			http.SetCookie(w, &http.Cookie{Name: "PHPSESSID", Value: "sess-1"})
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<form id="frm-login"><input type="hidden" name="token" value="tok_secret_123"></form>`))

		case ucpAjaxPath:
			_ = r.ParseForm()
			if r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
				t.Errorf("отсутствует X-Requested-With")
			}
			if r.URL.Query().Get("command") == "checkPasswordReminder" {
				wantB64 := base64.StdEncoding.EncodeToString([]byte("test-ucp-pass"))
				if r.Form.Get("password") != wantB64 || r.Form.Get("username") != "crm-recordings" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":true,"message":"","usertype":"ucp"}`))
				return
			}
			if r.Form.Get("module") == "User" && r.Form.Get("command") == "login" {
				if r.Form.Get("token") != "tok_secret_123" || r.Form.Get("password") != "test-ucp-pass" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				loginCount.Add(1)
				http.SetCookie(w, &http.Cookie{Name: "PHPSESSID", Value: "sess-auth"})
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":true,"message":""}`))
				return
			}

		case ucpDownloadPath:
			if forceExpired.Swap(false) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"status":"false","message":"forbidden"}`))
				return
			}
			ext := r.URL.Query().Get("ext")
			msgid := r.URL.Query().Get("msgid")
			if ext == "153" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"ajaxRequest declined"}`))
				return
			}
			if msgid == "999_999" {
				w.Header().Set("Content-Type", "text/html;charset=UTF-8")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`<!DOCTYPE html><!-- Whoops\Exception\ErrorException -->`))
				return
			}
			if msgid != "1793364034_43219" || ext != "151" {
				t.Errorf("неожиданные параметры msgid=%q ext=%q", msgid, ext)
			}
			w.Header().Set("Content-Type", "audio/x-wav")
			w.Header().Set("Content-Disposition", `attachment;filename="call-151.wav"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(wavPayload)
		}
	}))
	defer srv.Close()

	ucp := NewUCPClient(Config{
		BaseURL:        srv.URL,
		UCPUsername:    "crm-recordings",
		UCPPassword:    "test-ucp-pass",
		MaxAudioConcur: 2,
	}, &http.Transport{})

	// 1. Первый успешный запрос
	stream, err := ucp.DownloadAudio(context.Background(), "1793364034.43219", "151")
	if err != nil {
		t.Fatalf("DownloadAudio: %v", err)
	}
	gotBytes, _ := io.ReadAll(stream.Body)
	stream.Body.Close()
	if !bytes.Equal(gotBytes, wavPayload) || stream.Filename != "call-151.wav" || stream.ContentType != "audio/wav" {
		t.Fatalf("неверный ответ аудио: len=%d fn=%q ct=%q", len(gotBytes), stream.Filename, stream.ContentType)
	}
	if loginCount.Load() != 1 {
		t.Fatalf("loginCount = %d, want 1", loginCount.Load())
	}

	// 2. Истёкшая сессия → авто-перелогин и успешный retry
	forceExpired.Store(true)
	stream2, err := ucp.DownloadAudio(context.Background(), "1793364034.43219", "151")
	if err != nil {
		t.Fatalf("DownloadAudio после релогина: %v", err)
	}
	stream2.Body.Close()
	if loginCount.Load() != 2 {
		t.Fatalf("loginCount = %d, want 2", loginCount.Load())
	}

	// 3. Запрещённый ext=153 → ErrForbidden БЕЗ перелогина
	if _, err := ucp.DownloadAudio(context.Background(), "1793364034.43219", "153"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ожидалась ErrForbidden, получено %v", err)
	}
	if loginCount.Load() != 2 {
		t.Fatalf("403 не должен вызывать перелогин, loginCount = %d", loginCount.Load())
	}

	// 4. Несуществующий msgid (Whoops 500) → ErrNotFound БЕЗ перелогина
	if _, err := ucp.DownloadAudio(context.Background(), "999.999", "151"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ожидалась ErrNotFound, получено %v", err)
	}
	if loginCount.Load() != 2 {
		t.Fatalf("Whoops 500 не должен вызывать перелогин, loginCount = %d", loginCount.Load())
	}
}

type stubAudio struct {
	wav []byte
	err error
}

func (a *stubAudio) DownloadAudio(_ context.Context, uniqueID, ext string) (*AudioStream, error) {
	if a.err != nil {
		return nil, a.err
	}
	return &AudioStream{
		Body:          io.NopCloser(bytes.NewReader(a.wav)),
		ContentType:   "audio/wav",
		ContentLength: int64(len(a.wav)),
		Filename:      "rec-" + ext + "-" + uniqueID + ".wav",
	}, nil
}

func TestHandlersEndToEnd(t *testing.T) {
	loc := time.FixedZone("MSK", 3*3600)
	fetcher := &stubFetcher{
		calls: make(map[string]int),
		data: map[string][]CDRRecord{
			"2026-10-30": {
				{ID: "1", UniqueID: "1793364034.43219", LinkedID: "1793364034.43219", CallDate: "2026-10-30 15:40:34", Src: "+79493058842", Dst: "151", Duration: 260, Billsec: 256, Disposition: "ANSWERED", RecordingFile: "rec1.wav"},
				{ID: "2", UniqueID: "1793365191.43238", LinkedID: "1793365191.43238", CallDate: "2026-10-30 15:59:51", Src: "+79493058842", Dst: "151", Duration: 7, Billsec: 0, Disposition: "NO ANSWER", RecordingFile: ""},
				{ID: "3", UniqueID: "1793366000.43250", LinkedID: "1793366000.43250", CallDate: "2026-10-30 16:10:00", Src: "+79490001122", Dst: "151", Duration: 12, Billsec: 0, Disposition: "BUSY", RecordingFile: ""},
			},
		},
	}

	cfg := Config{
		MaxRangeDays:    31,
		MaxConcurrent:   2,
		PastCacheTTL:    time.Hour,
		TodayCacheTTL:   time.Minute,
		MaxAggCacheDays: 10,
		MaxRawCacheDays: 10,
		RequestTimeout:  5 * time.Second,
		Departments:     DefaultDepartments(),
		Location:        loc,
	}
	store := NewDayStore(fetcher, cfg)
	store.nowFn = func() time.Time { return time.Date(2026, 10, 30, 18, 0, 0, 0, loc) }

	h := NewHandler(cfg, store, &stubAudio{wav: []byte("RIFF....WAVE")})
	r := chi.NewRouter()
	r.Get("/departments", h.Departments())
	r.Get("/report", h.Report())
	r.Get("/records", h.Records())
	r.Get("/records/{uniqueid}/audio", h.Audio())

	t.Run("departments возвращает 9 подразделений", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/departments", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		var out struct {
			Items []Department `json:"items"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if len(out.Items) != 9 || out.Items[1].Code != "099" {
			t.Fatalf("items = %+v", out.Items)
		}
	})

	t.Run("report с будущим dateTo не ходит за будущие дни и поддерживает numbers", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/report?dateFrom=2026-10-30&dateTo=2026-11-01&numbers=151,099", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		if fetcher.calls["2026-10-31"] != 0 || fetcher.calls["2026-11-01"] != 0 {
			t.Errorf("не должен был запрашивать будущие дни: %+v", fetcher.calls)
		}
		var out ReportResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if len(out.Departments) != 2 || out.Departments[0].Code != "151" || out.Departments[0].Total.Count != 3 {
			t.Errorf("report = %+v", out.Departments)
		}
	})

	t.Run("report валидация периода", func(t *testing.T) {
		for _, u := range []string{
			"/report",
			"/report?dateFrom=2026-10-30&dateTo=2026-10-29",
			"/report?dateFrom=2026-01-01&dateTo=2026-03-01",
			"/report?dateFrom=bad&dateTo=2026-10-30",
		} {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400", u, rec.Code)
			}
		}
	})

	t.Run("records фильтрация disposition=NO_ANSWER,BUSY и groupBy=caller и CSV", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/records?date=2026-10-30&number=151&disposition=NO_ANSWER,BUSY", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		var out RecordsResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out.Total != 2 || len(out.Items) != 2 {
			t.Fatalf("expected 2 filtered records, got %+v", out)
		}

		// groupBy=caller без фильтра disposition
		rec2 := httptest.NewRecorder()
		r.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/records?date=2026-10-30&number=151&groupBy=caller", nil))
		var out2 RecordsResponse
		_ = json.Unmarshal(rec2.Body.Bytes(), &out2)
		if len(out2.Callers) != 2 || out2.Callers[0].Src != "+79493058842" || out2.Callers[0].Total != 2 {
			t.Fatalf("unexpected callers: %+v", out2.Callers)
		}

		// CSV с UTF-8 BOM и ;
		rec3 := httptest.NewRecorder()
		r.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/records?date=2026-10-30&number=151&format=csv", nil))
		if rec3.Code != http.StatusOK || !bytes.HasPrefix(rec3.Body.Bytes(), []byte{0xEF, 0xBB, 0xBF}) || !strings.Contains(rec3.Body.String(), ";") {
			t.Fatalf("CSV формат неверен: status=%d body=%q", rec3.Code, rec3.Body.String())
		}
	})

	t.Run("audio inline vs download=1", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/records/1793364034.43219/audio?ext=151", nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/wav" || !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "inline;") {
			t.Fatalf("inline audio headers = %v status=%d", rec.Header(), rec.Code)
		}

		rec2 := httptest.NewRecorder()
		r.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/records/1793364034.43219/audio?ext=151&download=1", nil))
		if rec2.Code != http.StatusOK || !strings.HasPrefix(rec2.Header().Get("Content-Disposition"), "attachment;") {
			t.Fatalf("download audio headers = %v status=%d", rec2.Header(), rec2.Code)
		}
	})
}
