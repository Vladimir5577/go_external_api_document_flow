package buh

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go_external_api_document_flow/internal/config"
	"go_external_api_document_flow/internal/middleware"

	"github.com/go-chi/chi/v5"
)

func newTestRouter(t *testing.T, cfg config.BuhConfig, roles ...string) *chi.Mux {
	t.Helper()
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := context.WithValue(req.Context(), middleware.UserContextKey, middleware.UserClaims{ID: 1, Username: "admin", Roles: roles})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	New(cfg).Mount(r)
	return r
}

func TestBuhModule(t *testing.T) {
	var gotAuth, gotPath, gotMethod, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotMethod = r.Method
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)

		switch r.URL.Path {
		case "/accounts":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"count":1,"items":[{"code":"62.01"}]}`))
		case "/turnovers":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"rows":[]}`))
		case "/ping":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad ping"}`))
		case "/organizations":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		}
	}))
	defer upstream.Close()

	cfg := config.BuhConfig{
		APIURL:   upstream.URL,
		User:     "u1",
		Password: "p1",
		Timeout:  5 * time.Second,
	}

	t.Run("non-admin gets 403", func(t *testing.T) {
		r := newTestRouter(t, cfg, "ROLE_ANALYTIC")
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/spa/api/external-api/buh/accounts", nil)
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("admin gets accounts with Basic Auth", func(t *testing.T) {
		r := newTestRouter(t, cfg, "ROLE_ADMIN")
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/spa/api/external-api/buh/accounts", nil)
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if gotMethod != http.MethodGet || gotPath != "/accounts" {
			t.Fatalf("upstream call = %s %s, want GET /accounts", gotMethod, gotPath)
		}
		if !strings.HasPrefix(gotAuth, "Basic ") {
			t.Fatalf("Authorization header = %q, want Basic ...", gotAuth)
		}
		if !strings.Contains(rec.Body.String(), `"62.01"`) {
			t.Fatalf("body = %s", rec.Body.String())
		}
	})

	t.Run("turnovers POST forwards body", func(t *testing.T) {
		r := newTestRouter(t, cfg, "ROLE_ADMIN")
		rec := httptest.NewRecorder()
		body := `{"organizations":["x"],"accounts":["51"],"date_from":"2026-01-01","date_to":"2026-01-07","group_by":"total","include_children":false}`
		req := httptest.NewRequest(http.MethodPost, "/spa/api/external-api/buh/turnovers", strings.NewReader(body))
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if gotMethod != http.MethodPost || gotPath != "/turnovers" || gotBody != body {
			t.Fatalf("got %s %s body=%s", gotMethod, gotPath, gotBody)
		}
	})

	t.Run("unconfigured returns 503", func(t *testing.T) {
		r := newTestRouter(t, config.BuhConfig{}, "ROLE_ADMIN")
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/spa/api/external-api/buh/accounts", nil)
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})

	t.Run("upstream 400 stays 400 and 401 becomes 502", func(t *testing.T) {
		r := newTestRouter(t, cfg, "ROLE_ADMIN")

		rec400 := httptest.NewRecorder()
		r.ServeHTTP(rec400, httptest.NewRequest(http.MethodGet, "/spa/api/external-api/buh/ping", nil))
		if rec400.Code != http.StatusBadRequest || !strings.Contains(rec400.Body.String(), "bad ping") {
			t.Fatalf("ping status=%d body=%s", rec400.Code, rec400.Body.String())
		}

		rec401 := httptest.NewRecorder()
		r.ServeHTTP(rec401, httptest.NewRequest(http.MethodGet, "/spa/api/external-api/buh/organizations", nil))
		if rec401.Code != http.StatusBadGateway {
			t.Fatalf("organizations status=%d want 502", rec401.Code)
		}
	})
}

func TestFinanceSummary(t *testing.T) {
	var (
		mu           sync.Mutex
		turnoverReqs []upstreamTurnoversRequest
	)
	resetReqs := func() {
		mu.Lock()
		turnoverReqs = nil
		mu.Unlock()
	}
	findReqs := func() (debitReq, otherReq upstreamTurnoversRequest, ok bool) {
		mu.Lock()
		defer mu.Unlock()
		if len(turnoverReqs) != 2 {
			return debitReq, otherReq, false
		}
		var hasDebit, hasOther bool
		for _, req := range turnoverReqs {
			if req.IncludeChildren {
				debitReq = req
				hasDebit = true
			} else {
				otherReq = req
				hasOther = true
			}
		}
		return debitReq, otherReq, hasDebit && hasOther
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch r.URL.Path {
		case "/accounts":
			_, _ = w.Write([]byte(`{
				"items": [
					{"code":"62.01","name":"Покупатели","parent_code":"62","has_children":true,"deleted":false},
					{"code":"62.01.1","name":"Покупатели (Ленинский район)","parent_code":"62.01","has_children":false,"deleted":false},
					{"code":"60.02","name":"Авансы выданные","parent_code":"60","has_children":false,"deleted":false},
					{"code":"60.01","name":"Поставщики","parent_code":"60","has_children":false,"deleted":false},
					{"code":"62.02","name":"Авансы полученные","parent_code":"62","has_children":false,"deleted":true},
					{"code":"70","name":"Зарплата","parent_code":"","has_children":false,"deleted":false},
					{"code":"68.01","name":"НДФЛ","parent_code":"68","has_children":false,"deleted":false},
					{"code":"51","name":"Расчётный счёт","parent_code":"","has_children":false,"deleted":false}
				]
			}`))
		case "/turnovers":
			var req upstreamTurnoversRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			turnoverReqs = append(turnoverReqs, req)
			mu.Unlock()
			if req.GroupBy == "total" {
				if req.IncludeChildren {
					// 1 week debit with child 62.01.1 returned as separate row
					_, _ = w.Write([]byte(`{
						"rows": [
							{"period_end":"2026-01-11","organization":"1FC97936-A783-11ED-BA9D-7085C26A3D6B","account":"62.01","closing_dt":900.126,"closing_kt":0,"turnover_kt":0},
							{"period_end":"2026-01-11","organization":"1FC97936-A783-11ED-BA9D-7085C26A3D6B","account":"62.01.1","closing_dt":100,"closing_kt":0,"turnover_kt":0},
							{"period_end":"2026-01-11","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"60.02","closing_dt":-1234.56,"closing_kt":0,"turnover_kt":0},
							{"period_end":"2026-01-11","organization":"dc00bbd3-4f17-11ef-ba7b-00155d06050b","account":"62.01","closing_dt":777777,"closing_kt":0,"turnover_kt":0}
						]
					}`))
					return
				}
				// 1 week other sections: credit, salary, taxes, cashflow
				_, _ = w.Write([]byte(`{
					"rows": [
						{"period_end":"2026-01-11","organization":"dc00bbcc-4f17-11ef-ba7b-00155d06050b","account":"60.01","closing_dt":0,"closing_kt":500.5,"turnover_dt":0,"turnover_kt":0},
						{"period_end":"2026-01-11","organization":"dc00bbcc-4f17-11ef-ba7b-00155d06050b","account":"70","closing_dt":0,"closing_kt":0,"turnover_dt":0,"turnover_kt":300000},
						{"period_end":"2026-01-11","organization":"dc00bbcc-4f17-11ef-ba7b-00155d06050b","account":"68.01","closing_dt":0,"closing_kt":0,"turnover_dt":0,"turnover_kt":45000.25},
						{"period_end":"2026-01-11","organization":"dc00bbcc-4f17-11ef-ba7b-00155d06050b","account":"51","closing_dt":0,"closing_kt":0,"turnover_dt":120000.75,"turnover_kt":85000.5}
					]
				}`))
				return
			}
			// Multi-week: 2025-12-29..2026-01-04 (2026-W01) and 2026-01-05..2026-01-11 (2026-W02)
			if req.IncludeChildren {
				_, _ = w.Write([]byte(`{
					"rows": [
						{"period_end":"2025-12-30","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"62.01","closing_dt":999,"closing_kt":0,"turnover_kt":0},
						{"period_end":"2026-01-04T00:00:00","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"62.01","closing_dt":100,"closing_kt":0,"turnover_kt":0},
						{"period_end":"2026-01-11","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"62.01","closing_dt":200,"closing_kt":0,"turnover_kt":0}
					]
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"rows": [
					{"period_end":"2025-12-30","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"70","closing_dt":0,"closing_kt":0,"turnover_dt":0,"turnover_kt":10},
					{"period_end":"2026-01-02","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"70","closing_dt":0,"closing_kt":0,"turnover_dt":0,"turnover_kt":25.5},
					{"period_end":"2026-01-07","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"70","closing_dt":0,"closing_kt":0,"turnover_dt":0,"turnover_kt":40},
					{"period_end":"2025-12-30","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"51","closing_dt":0,"closing_kt":0,"turnover_dt":500,"turnover_kt":100},
					{"period_end":"2026-01-03","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"51","closing_dt":0,"closing_kt":0,"turnover_dt":250.5,"turnover_kt":50.25},
					{"period_end":"2026-01-07","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"51","closing_dt":0,"closing_kt":0,"turnover_dt":900,"turnover_kt":300}
				]
			}`))
		}
	}))
	defer upstream.Close()

	cfg := config.BuhConfig{
		APIURL:   upstream.URL,
		User:     "u1",
		Password: "p1",
		Timeout:  5 * time.Second,
	}
	r := newTestRouter(t, cfg, "ROLE_ADMIN")

	t.Run("single week uses group_by=total and aggregates all 6 sections", func(t *testing.T) {
		resetReqs()
		payload := `{
			"dateFrom":"2026-01-06",
			"dateTo":"2026-01-09",
			"debitAccounts":["62.01","60.02","62.01"],
			"creditAccounts":["60.01","62.02"],
			"salaryAccounts":["70"],
			"taxesAccounts":["68.01"],
			"cashflowAccounts":["51"]
		}`
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/spa/api/external-api/buh/finance-summary", strings.NewReader(payload)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		debitReq, otherReq, ok := findReqs()
		if !ok {
			t.Fatalf("expected 1 debit (include_children=true) and 1 other (include_children=false) request, got %+v", turnoverReqs)
		}
		if debitReq.GroupBy != "total" || debitReq.DateFrom != "2026-01-05" || debitReq.DateTo != "2026-01-11" || len(debitReq.Organizations) != 7 {
			t.Fatalf("unexpected debit turnovers req: %+v", debitReq)
		}
		if otherReq.GroupBy != "total" || otherReq.DateFrom != "2026-01-05" || otherReq.DateTo != "2026-01-11" || len(otherReq.Organizations) != 7 {
			t.Fatalf("unexpected other turnovers req: %+v", otherReq)
		}

		var got financeSummaryResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(got.Weeks) != 1 || len(got.Branches) != 7 {
			t.Fatalf("weeks=%d branches=%d", len(got.Weeks), len(got.Branches))
		}
		if len(got.Warnings) != 1 {
			t.Fatalf("global warnings = %v, want 1 (deleted 62.02 only; 62.01 has include_children=true)", got.Warnings)
		}

		w0 := got.Weeks[0]
		if w0.StartDate != "2026-01-05" || w0.EndDate != "2026-01-11" || w0.SnapshotDate != "2026-01-11" || w0.ISOYear != 2026 || w0.ISOWeek != 2 {
			t.Fatalf("unexpected week meta: %+v", w0)
		}
		// Амвросиевский (777777) must be ignored.
		if w0.Debit.Rows[0].MetricKey != "finance_debit_head_office" || w0.Debit.Rows[0].ByAccount["62.01"] != 1000.13 || w0.Debit.Rows[0].ByAccount["60.02"] != -1234.56 {
			t.Fatalf("unexpected head_office debit row: %+v", w0.Debit.Rows[0])
		}
		if w0.Debit.GrandTotal != -234.43 {
			t.Fatalf("debit grandTotal = %v, want -234.43", w0.Debit.GrandTotal)
		}
		if w0.Credit.GrandTotal != 500.5 || w0.Salary.GrandTotal != 300000 || w0.Taxes.GrandTotal != 45000.25 || w0.Inflow.GrandTotal != 120000.75 || w0.Outflow.GrandTotal != 85000.5 {
			t.Fatalf("unexpected section grand totals: credit=%v salary=%v taxes=%v inflow=%v outflow=%v", w0.Credit.GrandTotal, w0.Salary.GrandTotal, w0.Taxes.GrandTotal, w0.Inflow.GrandTotal, w0.Outflow.GrandTotal)
		}
		if len(w0.Warnings) != 1 || !strings.Contains(w0.Warnings[0], "-1 234,56 руб.") {
			t.Fatalf("unexpected week warnings: %v", w0.Warnings)
		}
	})

	t.Run("multi-week uses group_by=day, balances on Sunday only, turnovers summed Mon-Sun", func(t *testing.T) {
		resetReqs()
		payload := `{
			"dateFrom":"2025-12-31",
			"dateTo":"2026-01-08",
			"debitAccounts":["62.01"],
			"creditAccounts":["60.01"],
			"salaryAccounts":["70"],
			"taxesAccounts":["68.01"],
			"cashflowAccounts":["51"]
		}`
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/spa/api/external-api/buh/finance-summary", strings.NewReader(payload)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		debitReq, otherReq, ok := findReqs()
		if !ok {
			t.Fatalf("expected 1 debit + 1 other request, got %+v", turnoverReqs)
		}
		if debitReq.GroupBy != "day" || debitReq.DateFrom != "2025-12-29" || debitReq.DateTo != "2026-01-11" {
			t.Fatalf("unexpected debit turnovers req: %+v", debitReq)
		}
		if otherReq.GroupBy != "day" || otherReq.DateFrom != "2025-12-29" || otherReq.DateTo != "2026-01-11" {
			t.Fatalf("unexpected other turnovers req: %+v", otherReq)
		}

		var got financeSummaryResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(got.Weeks) != 2 {
			t.Fatalf("weeks = %d, want 2", len(got.Weeks))
		}
		// Week 1: 2025-12-29..2026-01-04 (2026-W01). Dec 30 balance 999 must NOT be included; Sunday Jan 4 balance 100 must be used.
		// Salary sums Dec 30 (10) + Jan 2 (25.5) = 35.5. Inflow sums 500 + 250.5 = 750.5. Outflow sums 100 + 50.25 = 150.25.
		if got.Weeks[0].ISOYear != 2026 || got.Weeks[0].ISOWeek != 1 || got.Weeks[0].Debit.GrandTotal != 100 || got.Weeks[0].Salary.GrandTotal != 35.5 || got.Weeks[0].Inflow.GrandTotal != 750.5 || got.Weeks[0].Outflow.GrandTotal != 150.25 {
			t.Fatalf("week0 = %+v", got.Weeks[0])
		}
		if got.Weeks[1].ISOYear != 2026 || got.Weeks[1].ISOWeek != 2 || got.Weeks[1].Debit.GrandTotal != 200 || got.Weeks[1].Salary.GrandTotal != 40 || got.Weeks[1].Inflow.GrandTotal != 900 || got.Weeks[1].Outflow.GrandTotal != 300 {
			t.Fatalf("week1 = %+v", got.Weeks[1])
		}
	})

	t.Run("warns when debitAccounts contains both parent and child account", func(t *testing.T) {
		resetReqs()
		payload := `{
			"dateFrom":"2026-01-06",
			"dateTo":"2026-01-09",
			"debitAccounts":["62.01","62.01.1"],
			"creditAccounts":["60.01"],
			"salaryAccounts":["70"],
			"taxesAccounts":["68.01"],
			"cashflowAccounts":["51"]
		}`
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/spa/api/external-api/buh/finance-summary", strings.NewReader(payload)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var got financeSummaryResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "62.01.1") || !strings.Contains(got.Warnings[0], "62.01") {
			t.Fatalf("expected overlap warning for 62.01.1/62.01, got %v", got.Warnings)
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want string
		}{
			{"invalid date", `{"dateFrom":"bad","dateTo":"2026-01-05"}`, "Некорректная начальная дата"},
			{"reversed range", `{"dateFrom":"2026-01-10","dateTo":"2026-01-05"}`, "Конечная дата не может быть раньше"},
			{"over 52 weeks", `{"dateFrom":"2025-01-01","dateTo":"2026-02-01","debitAccounts":["62.01"],"creditAccounts":["60.01"],"salaryAccounts":["70"],"taxesAccounts":["68.01"],"cashflowAccounts":["51"]}`, "максимум 52"},
			{"missing account list", `{"dateFrom":"2026-01-05","dateTo":"2026-01-05"}`, "Укажите список счетов дебиторки"},
			{"empty account list", `{"dateFrom":"2026-01-05","dateTo":"2026-01-05","debitAccounts":["  "],"creditAccounts":["60.01"],"salaryAccounts":["70"],"taxesAccounts":["68.01"],"cashflowAccounts":["51"]}`, "Укажите хотя бы один номер счёта дебиторки"},
			{"unknown account in 1C", `{"dateFrom":"2026-01-05","dateTo":"2026-01-05","debitAccounts":["99.99"],"creditAccounts":["60.01"],"salaryAccounts":["70"],"taxesAccounts":["68.01"],"cashflowAccounts":["51"]}`, "Не найдены счета в плане счетов 1С: 99.99"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/spa/api/external-api/buh/finance-summary", strings.NewReader(tc.body)))
				if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
					t.Fatalf("status=%d body=%s want substring %q", rec.Code, rec.Body.String(), tc.want)
				}
			})
		}
	})

	t.Run("formatRuAmount", func(t *testing.T) {
		if got := formatRuAmount(-1234567.89); got != "-1 234 567,89" {
			t.Fatalf("got %q", got)
		}
		if got := formatRuAmount(-0.5); got != "-0,50" {
			t.Fatalf("got %q", got)
		}
		if got := formatRuAmount(100); got != "100,00" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestMechanicsSummary(t *testing.T) {
	var lastReq upstreamTurnoversRequest
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch r.URL.Path {
		case "/accounts":
			_, _ = w.Write([]byte(`{
				"items": [
					{"code":"10.03.1","name":"Топливо на складе","parent_code":"10.03","has_children":false,"deleted":false},
					{"code":"10.03.2","name":"Топливо в баке","parent_code":"10.03","has_children":false,"deleted":false},
					{"code":"10.3С.1","name":"Топливо на складе СУБСИДИЯ","parent_code":"10.03","has_children":false,"deleted":false},
					{"code":"10.3С.2","name":"Топливо в баке СУБСИДИЯ","parent_code":"10.03","has_children":false,"deleted":false},
					{"code":"10.03.3","name":"ГСМ","parent_code":"10.03","has_children":false,"deleted":false},
					{"code":"10.3С.3","name":"ГСМ СУБСИДИЯ","parent_code":"10.03","has_children":false,"deleted":false}
				]
			}`))
		case "/turnovers":
			if err := json.NewDecoder(r.Body).Decode(&lastReq); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{
				"rows": [
					{"period_end":"2026-01-11","organization":"1fc97936-a783-11ed-ba9d-7085c26a3d6b","account":"10.03.1","turnover_dt":1000,"turnover_kt":9999},
					{"period_end":"2026-01-11","organization":"dc00bbcc-4f17-11ef-ba7b-00155d06050b","account":"10.3С.1","turnover_dt":2800.5,"turnover_kt":7777},
					{"period_end":"2026-01-11","organization":"dc00bbcc-4f17-11ef-ba7b-00155d06050b","account":"10.03.3","turnover_dt":1111,"turnover_kt":450.25},
					{"period_end":"2026-01-11","organization":"dc00bbcc-4f17-11ef-ba7b-00155d06050b","account":"10.3С.3","turnover_dt":2222,"turnover_kt":49.75}
				]
			}`))
		}
	}))
	defer upstream.Close()

	cfg := config.BuhConfig{
		APIURL:   upstream.URL,
		User:     "u1",
		Password: "p1",
		Timeout:  5 * time.Second,
	}
	r := newTestRouter(t, cfg, "ROLE_ADMIN")

	payload := `{
		"dateFrom":"2026-01-06",
		"dateTo":"2026-01-09",
		"fuelAccounts":["10.03.1","10.3С.1"],
		"lubricantsAccounts":["10.03.3","10.3С.3"]
	}`
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/spa/api/external-api/buh/mechanics-summary", strings.NewReader(payload)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if lastReq.IncludeChildren || lastReq.GroupBy != "total" || len(lastReq.Organizations) != 7 {
		t.Fatalf("unexpected turnovers req: %+v", lastReq)
	}

	var got mechanicsSummaryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.Weeks) != 1 {
		t.Fatalf("weeks = %d, want 1", len(got.Weeks))
	}
	w0 := got.Weeks[0]
	if w0.Fuel.Rows[0].MetricKey != "mechanic_fuel_cost_head_office" || w0.Lubricants.Rows[0].MetricKey != "mechanic_lubricants_cost_head_office" {
		t.Fatalf("unexpected metric keys: fuel=%s lubricants=%s", w0.Fuel.Rows[0].MetricKey, w0.Lubricants.Rows[0].MetricKey)
	}
	if w0.Fuel.GrandTotal != 3800.5 || w0.Lubricants.GrandTotal != 500 {
		t.Fatalf("unexpected totals: fuel=%v lubricants=%v", w0.Fuel.GrandTotal, w0.Lubricants.GrandTotal)
	}
}
