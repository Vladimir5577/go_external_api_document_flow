package buh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go_external_api_document_flow/internal/platform/httpx"
)

const (
	maxFinanceAccounts = 50
	maxFinanceWeeks    = 52
)

type financeBranch struct {
	Slug  string
	UID   string
	Label string
}

func (b financeBranch) metricKey(section string) string {
	return "finance_" + section + "_" + b.Slug
}

// Ровно 7 подразделений, участвующих в финансовом отчёте (Амвросиевский и Ясиноватский исключены).
var financeBranches = []financeBranch{
	{Slug: "head_office", UID: "1fc97936-a783-11ed-ba9d-7085c26a3d6b", Label: "ГУП ДНР"},
	{Slug: "donetsk", UID: "dc00bbcc-4f17-11ef-ba7b-00155d06050b", Label: "ДОНЕЦКИЙ ФИЛИАЛ"},
	{Slug: "mariupol", UID: "dc00bbed-4f17-11ef-ba7b-00155d06050b", Label: "МАРИУПОЛЬСКИЙ ФИЛИАЛ"},
	{Slug: "makeevka", UID: "e4679d16-53e2-11ef-ba7b-00155d06050b", Label: "МАКЕЕВСКИЙ ФИЛИАЛ"},
	{Slug: "shakhtersk", UID: "dc00bbe1-4f17-11ef-ba7b-00155d06050b", Label: "ШАХТЕРСКИЙ ФИЛИАЛ"},
	{Slug: "gorlovka", UID: "dc00bbe6-4f17-11ef-ba7b-00155d06050b", Label: "ГОРЛОВСКИЙ ФИЛИАЛ"},
	{Slug: "enakievo", UID: "dc00bbda-4f17-11ef-ba7b-00155d06050b", Label: "ЕНАКИЕВСКИЙ ФИЛИАЛ"},
}

type financeSummaryRequestRaw struct {
	DateFrom         string          `json:"dateFrom"`
	DateTo           string          `json:"dateTo"`
	DebitAccounts    json.RawMessage `json:"debitAccounts"`
	CreditAccounts   json.RawMessage `json:"creditAccounts"`
	SalaryAccounts   json.RawMessage `json:"salaryAccounts"`
	TaxesAccounts    json.RawMessage `json:"taxesAccounts"`
	CashflowAccounts json.RawMessage `json:"cashflowAccounts"`
}

type financeSummaryInput struct {
	dateFrom         string
	dateTo           string
	startMonday      time.Time
	endMonday        time.Time
	debitAccounts    []string
	creditAccounts   []string
	salaryAccounts   []string
	taxesAccounts    []string
	cashflowAccounts []string
}

type financeAccountInfo struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	HasChildren bool   `json:"hasChildren"`
}

type financeBranchMeta struct {
	Slug  string `json:"slug"`
	Label string `json:"label"`
}

type financeSectionRow struct {
	Slug      string             `json:"slug"`
	MetricKey string             `json:"metricKey"`
	Label     string             `json:"label"`
	ByAccount map[string]float64 `json:"byAccount"`
	Total     float64            `json:"total"`
}

type financeSection struct {
	Rows          []financeSectionRow `json:"rows"`
	AccountTotals map[string]float64  `json:"accountTotals"`
	GrandTotal    float64             `json:"grandTotal"`
}

type financeWeekSummary struct {
	StartDate    string         `json:"startDate"`
	EndDate      string         `json:"endDate"`
	SnapshotDate string         `json:"snapshotDate"`
	ISOYear      int            `json:"isoYear"`
	ISOWeek      int            `json:"isoWeek"`
	Debit        financeSection `json:"debit"`
	Credit       financeSection `json:"credit"`
	Salary       financeSection `json:"salary"`
	Taxes        financeSection `json:"taxes"`
	Inflow       financeSection `json:"inflow"`
	Outflow      financeSection `json:"outflow"`
	Warnings     []string       `json:"warnings"`
}

type financeSummaryResponse struct {
	DateFrom         string               `json:"dateFrom"`
	DateTo           string               `json:"dateTo"`
	DebitAccounts    []financeAccountInfo `json:"debitAccounts"`
	CreditAccounts   []financeAccountInfo `json:"creditAccounts"`
	SalaryAccounts   []financeAccountInfo `json:"salaryAccounts"`
	TaxesAccounts    []financeAccountInfo `json:"taxesAccounts"`
	CashflowAccounts []financeAccountInfo `json:"cashflowAccounts"`
	Branches         []financeBranchMeta  `json:"branches"`
	Weeks          []financeWeekSummary `json:"weeks"`
	Warnings       []string             `json:"warnings"`
}

type upstreamAccount struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	ParentCode  string `json:"parent_code"`
	HasChildren bool   `json:"has_children"`
	Deleted     bool   `json:"deleted"`
}

type upstreamTurnoversRequest struct {
	Organizations   []string `json:"organizations"`
	Accounts        []string `json:"accounts"`
	DateFrom        string   `json:"date_from"`
	DateTo          string   `json:"date_to"`
	GroupBy         string   `json:"group_by"`
	IncludeChildren bool     `json:"include_children"`
}

type upstreamTurnoverRow struct {
	PeriodEnd    string  `json:"period_end"`
	Organization string  `json:"organization"`
	Account      string  `json:"account"`
	ClosingDt    float64 `json:"closing_dt"`
	ClosingKt    float64 `json:"closing_kt"`
	TurnoverDt   float64 `json:"turnover_dt"`
	TurnoverKt   float64 `json:"turnover_kt"`
}

type buhHTTPError struct {
	status  int
	message string
}

func (e *buhHTTPError) Error() string {
	return e.message
}

type targetWeek struct {
	startDate string
	endDate   string
	isoYear   int
	isoWeek   int
}

// matrix: sunday (YYYY-MM-DD) -> lower(orgUID) -> accountCode -> float64
type sectionMatrix map[string]map[string]map[string]float64

func (m *Module) handleFinanceSummary(w http.ResponseWriter, r *http.Request) {
	if !m.isConfigured() {
		httpx.WriteError(w, http.StatusServiceUnavailable, unconfiguredMessage)
		return
	}

	input, err := parseFinanceSummaryInput(r)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	summary, err := m.calculateFinanceSummary(r.Context(), input)
	if err != nil {
		var httpErr *buhHTTPError
		if errors.As(err, &httpErr) {
			httpx.WriteError(w, httpErr.status, httpErr.message)
			return
		}
		httpx.WriteError(w, http.StatusBadGateway, err.Error())
		return
	}

	httpx.WriteJSON(w, http.StatusOK, summary)
}

func parseFinanceSummaryInput(r *http.Request) (*financeSummaryInput, error) {
	var raw financeSummaryRequestRaw
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(&raw); err != nil {
		return nil, httpx.ErrInvalidJSON
	}

	dateFrom := strings.TrimSpace(raw.DateFrom)
	dateFromTime, ok := parseStrictDate(dateFrom)
	if !ok {
		return nil, errors.New("Некорректная начальная дата (ожидается формат ГГГГ-ММ-ДД).")
	}

	dateTo := strings.TrimSpace(raw.DateTo)
	dateToTime, ok := parseStrictDate(dateTo)
	if !ok {
		return nil, errors.New("Некорректная конечная дата (ожидается формат ГГГГ-ММ-ДД).")
	}

	if dateToTime.Before(dateFromTime) {
		return nil, errors.New("Конечная дата не может быть раньше начальной.")
	}

	startMonday := isoWeekMonday(dateFromTime)
	endMonday := isoWeekMonday(dateToTime)
	weekCount := int(endMonday.Sub(startMonday)/(7*24*time.Hour)) + 1
	if weekCount > maxFinanceWeeks {
		return nil, fmt.Errorf("Слишком большой диапазон (максимум %d недели за один запрос).", maxFinanceWeeks)
	}

	debitAccounts, err := parseAccountList(raw.DebitAccounts, "дебиторки")
	if err != nil {
		return nil, err
	}
	creditAccounts, err := parseAccountList(raw.CreditAccounts, "кредиторки")
	if err != nil {
		return nil, err
	}
	salaryAccounts, err := parseAccountList(raw.SalaryAccounts, "зарплаты")
	if err != nil {
		return nil, err
	}
	taxesAccounts, err := parseAccountList(raw.TaxesAccounts, "налогов")
	if err != nil {
		return nil, err
	}
	cashflowAccounts, err := parseAccountList(raw.CashflowAccounts, "денежного потока")
	if err != nil {
		return nil, err
	}

	return &financeSummaryInput{
		dateFrom:         dateFrom,
		dateTo:           dateTo,
		startMonday:      startMonday,
		endMonday:        endMonday,
		debitAccounts:    debitAccounts,
		creditAccounts:   creditAccounts,
		salaryAccounts:   salaryAccounts,
		taxesAccounts:    taxesAccounts,
		cashflowAccounts: cashflowAccounts,
	}, nil
}

func parseStrictDate(raw string) (time.Time, bool) {
	if len(raw) != 10 {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", raw)
	if err != nil || t.Format("2006-01-02") != raw {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func isoWeekMonday(t time.Time) time.Time {
	wd := int(t.Weekday())
	if wd == 0 {
		wd = 7
	}
	return t.AddDate(0, 0, -(wd - 1))
}

func parseAccountList(raw json.RawMessage, label string) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("Укажите список счетов %s.", label)
	}

	var items []any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&items); err != nil {
		return nil, fmt.Errorf("Укажите список счетов %s.", label)
	}

	accounts := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))

	for _, item := range items {
		var code string
		switch v := item.(type) {
		case string:
			code = strings.TrimSpace(v)
		case json.Number:
			code = strings.TrimSpace(v.String())
		case bool:
			if v {
				code = "1"
			}
		default:
			continue
		}
		if code == "" {
			continue
		}
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		accounts = append(accounts, code)
	}

	if len(accounts) == 0 {
		return nil, fmt.Errorf("Укажите хотя бы один номер счёта %s.", label)
	}
	if len(accounts) > maxFinanceAccounts {
		return nil, fmt.Errorf("Слишком много счетов %s (максимум %d).", label, maxFinanceAccounts)
	}

	return accounts, nil
}

func (m *Module) calculateFinanceSummary(ctx context.Context, input *financeSummaryInput) (*financeSummaryResponse, error) {
	catalogItems, err := m.fetchUpstreamAccounts(ctx)
	if err != nil {
		return nil, err
	}

	catalog := make(map[string]upstreamAccount, len(catalogItems))
	for _, item := range catalogItems {
		code := strings.TrimSpace(item.Code)
		if code != "" {
			catalog[code] = item
		}
	}

	otherCodes := dedupeCodes(
		input.creditAccounts,
		input.salaryAccounts,
		input.taxesAccounts,
		input.cashflowAccounts,
	)
	otherCodesSet := make(map[string]struct{}, len(otherCodes))
	for _, code := range otherCodes {
		otherCodesSet[code] = struct{}{}
	}
	allRequestedCodes := dedupeCodes(input.debitAccounts, otherCodes)

	missingCodes := make([]string, 0)
	globalWarnings := make([]string, 0)
	catalogMeta := make(map[string]financeAccountInfo, len(allRequestedCodes))

	for _, code := range allRequestedCodes {
		entry, ok := catalog[code]
		if !ok {
			missingCodes = append(missingCodes, code)
			continue
		}

		name := strings.TrimSpace(entry.Name)
		nameSuffix := ""
		if name != "" {
			nameSuffix = fmt.Sprintf(" (%s)", name)
		}
		if _, inOther := otherCodesSet[code]; inOther && entry.HasChildren {
			globalWarnings = append(globalWarnings, fmt.Sprintf(
				"Счёт %s%s имеет субсчета — при запросе с include_children: false их суммы не учитываются.",
				code,
				nameSuffix,
			))
		}
		if entry.Deleted {
			globalWarnings = append(globalWarnings, fmt.Sprintf(
				"Счёт %s%s помечен на удаление в 1С.",
				code,
				nameSuffix,
			))
		}

		catalogMeta[code] = financeAccountInfo{
			Code:        code,
			Name:        name,
			HasChildren: entry.HasChildren,
		}
	}

	if len(missingCodes) > 0 {
		return nil, &buhHTTPError{
			status:  http.StatusBadRequest,
			message: "Не найдены счета в плане счетов 1С: " + strings.Join(missingCodes, ", "),
		}
	}

	debitCodesSet := make(map[string]struct{}, len(input.debitAccounts))
	for _, code := range input.debitAccounts {
		debitCodesSet[code] = struct{}{}
	}
	for _, code := range input.debitAccounts {
		if ancestor := findRequestedAncestor(code, debitCodesSet, catalog); ancestor != "" {
			globalWarnings = append(globalWarnings, fmt.Sprintf(
				"Счёт дебиторки %s является субсчётом %s — при include_children: true убедитесь, что 1С не дублирует его в родителе.",
				code,
				ancestor,
			))
		}
	}

	targetWeeks := make([]targetWeek, 0)
	targetSundays := make(map[string]struct{})
	dayToSunday := make(map[string]string)

	for cursor := input.startMonday; !cursor.After(input.endMonday); cursor = cursor.AddDate(0, 0, 7) {
		sunday := cursor.AddDate(0, 0, 6).Format("2006-01-02")
		isoYear, isoWeek := cursor.ISOWeek()
		targetWeeks = append(targetWeeks, targetWeek{
			startDate: cursor.Format("2006-01-02"),
			endDate:   sunday,
			isoYear:   isoYear,
			isoWeek:   isoWeek,
		})
		targetSundays[sunday] = struct{}{}
		for d := 0; d < 7; d++ {
			dayToSunday[cursor.AddDate(0, 0, d).Format("2006-01-02")] = sunday
		}
	}

	firstMonday := targetWeeks[0].startDate
	lastSunday := targetWeeks[len(targetWeeks)-1].endDate

	orgUIDs := make([]string, len(financeBranches))
	for i, branch := range financeBranches {
		orgUIDs[i] = branch.UID
	}

	// Диапазон с понедельника первой недели по воскресенье последней недели:
	// - дебиторка (closing_dt) и кредиторка (closing_kt) берутся строго на воскресенье;
	// - зарплата и налоги (turnover_kt), поступления (turnover_dt) и списания (turnover_kt)
	//   суммируются за все 7 дней каждой ISO-недели (Пн–Вс).
	groupBy := "day"
	if len(targetWeeks) == 1 {
		groupBy = "total"
	}

	// Дебиторка запрашивается отдельно с include_children: true (например, 62.01 + субсчёт 62.01.1);
	// кредиторка, зарплата, налоги и денежный поток остаются с include_children: false.
	// Оба запроса выполняются параллельно, чтобы не удваивать задержку на длинных диапазонах.
	turnoversCtx, cancelTurnovers := context.WithCancel(ctx)
	defer cancelTurnovers()

	var (
		debitTurnoverRows []upstreamTurnoverRow
		otherTurnoverRows []upstreamTurnoverRow
		debitErr          error
		otherErr          error
		wg                sync.WaitGroup
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		debitTurnoverRows, debitErr = m.fetchUpstreamTurnovers(turnoversCtx, upstreamTurnoversRequest{
			Organizations:   orgUIDs,
			Accounts:        input.debitAccounts,
			DateFrom:        firstMonday,
			DateTo:          lastSunday,
			GroupBy:         groupBy,
			IncludeChildren: true,
		})
		if debitErr != nil {
			cancelTurnovers()
		}
	}()
	go func() {
		defer wg.Done()
		otherTurnoverRows, otherErr = m.fetchUpstreamTurnovers(turnoversCtx, upstreamTurnoversRequest{
			Organizations:   orgUIDs,
			Accounts:        otherCodes,
			DateFrom:        firstMonday,
			DateTo:          lastSunday,
			GroupBy:         groupBy,
			IncludeChildren: false,
		})
		if otherErr != nil {
			cancelTurnovers()
		}
	}()
	wg.Wait()

	if debitErr != nil {
		return nil, debitErr
	}
	if otherErr != nil {
		return nil, otherErr
	}

	debitMatrix := newSectionMatrix(targetWeeks, input.debitAccounts)
	creditMatrix := newSectionMatrix(targetWeeks, input.creditAccounts)
	salaryMatrix := newSectionMatrix(targetWeeks, input.salaryAccounts)
	taxesMatrix := newSectionMatrix(targetWeeks, input.taxesAccounts)
	inflowMatrix := newSectionMatrix(targetWeeks, input.cashflowAccounts)
	outflowMatrix := newSectionMatrix(targetWeeks, input.cashflowAccounts)

	for _, row := range debitTurnoverRows {
		periodEnd := strings.TrimSpace(row.PeriodEnd)
		if len(periodEnd) > 10 {
			periodEnd = periodEnd[:10]
		}
		if _, isSunday := targetSundays[periodEnd]; !isSunday {
			continue
		}
		orgKey := strings.ToLower(strings.TrimSpace(row.Organization))
		code := resolveRequestedAccount(strings.TrimSpace(row.Account), debitCodesSet, catalog)
		addToMatrix(debitMatrix, periodEnd, orgKey, code, row.ClosingDt)
	}

	for _, row := range otherTurnoverRows {
		periodEnd := strings.TrimSpace(row.PeriodEnd)
		if len(periodEnd) > 10 {
			periodEnd = periodEnd[:10]
		}
		orgKey := strings.ToLower(strings.TrimSpace(row.Organization))
		code := strings.TrimSpace(row.Account)

		if _, isSunday := targetSundays[periodEnd]; isSunday {
			addToMatrix(creditMatrix, periodEnd, orgKey, code, row.ClosingKt)
		}

		if weekSunday, ok := dayToSunday[periodEnd]; ok {
			addToMatrix(salaryMatrix, weekSunday, orgKey, code, row.TurnoverKt)
			addToMatrix(taxesMatrix, weekSunday, orgKey, code, row.TurnoverKt)
			addToMatrix(inflowMatrix, weekSunday, orgKey, code, row.TurnoverDt)
			addToMatrix(outflowMatrix, weekSunday, orgKey, code, row.TurnoverKt)
		}
	}

	branchesMeta := make([]financeBranchMeta, len(financeBranches))
	for i, branch := range financeBranches {
		branchesMeta[i] = financeBranchMeta{
			Slug:  branch.Slug,
			Label: branch.Label,
		}
	}

	weeksPayload := make([]financeWeekSummary, 0, len(targetWeeks))
	for _, target := range targetWeeks {
		sunday := target.endDate

		debitSection, debitWarn := buildSection(
			debitMatrix[sunday],
			input.debitAccounts,
			"debit",
			"Отрицательное дебетовое сальдо (дебиторка)",
		)
		creditSection, creditWarn := buildSection(
			creditMatrix[sunday],
			input.creditAccounts,
			"credit",
			"Отрицательное кредитовое сальдо (кредиторка)",
		)
		salarySection, salaryWarn := buildSection(
			salaryMatrix[sunday],
			input.salaryAccounts,
			"salary",
			"Отрицательный оборот по кредиту (зарплата / ФОТ)",
		)
		taxesSection, taxesWarn := buildSection(
			taxesMatrix[sunday],
			input.taxesAccounts,
			"taxes",
			"Отрицательный оборот по кредиту (налоги)",
		)
		inflowSection, inflowWarn := buildSection(
			inflowMatrix[sunday],
			input.cashflowAccounts,
			"inflow",
			"Отрицательный оборот по дебету (поступления средств)",
		)
		outflowSection, outflowWarn := buildSection(
			outflowMatrix[sunday],
			input.cashflowAccounts,
			"outflow",
			"Отрицательный оборот по кредиту (списания средств)",
		)

		weekWarnings := make([]string, 0, len(debitWarn)+len(creditWarn)+len(salaryWarn)+len(taxesWarn)+len(inflowWarn)+len(outflowWarn))
		weekWarnings = append(weekWarnings, debitWarn...)
		weekWarnings = append(weekWarnings, creditWarn...)
		weekWarnings = append(weekWarnings, salaryWarn...)
		weekWarnings = append(weekWarnings, taxesWarn...)
		weekWarnings = append(weekWarnings, inflowWarn...)
		weekWarnings = append(weekWarnings, outflowWarn...)

		weeksPayload = append(weeksPayload, financeWeekSummary{
			StartDate:    target.startDate,
			EndDate:      target.endDate,
			SnapshotDate: sunday,
			ISOYear:      target.isoYear,
			ISOWeek:      target.isoWeek,
			Debit:        debitSection,
			Credit:       creditSection,
			Salary:       salarySection,
			Taxes:        taxesSection,
			Inflow:       inflowSection,
			Outflow:      outflowSection,
			Warnings:     weekWarnings,
		})
	}

	return &financeSummaryResponse{
		DateFrom:         input.dateFrom,
		DateTo:           input.dateTo,
		DebitAccounts:    mapAccountInfo(input.debitAccounts, catalogMeta),
		CreditAccounts:   mapAccountInfo(input.creditAccounts, catalogMeta),
		SalaryAccounts:   mapAccountInfo(input.salaryAccounts, catalogMeta),
		TaxesAccounts:    mapAccountInfo(input.taxesAccounts, catalogMeta),
		CashflowAccounts: mapAccountInfo(input.cashflowAccounts, catalogMeta),
		Branches:         branchesMeta,
		Weeks:          weeksPayload,
		Warnings:       globalWarnings,
	}, nil
}

func (m *Module) fetchUpstreamAccounts(ctx context.Context) ([]upstreamAccount, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+"/accounts", nil)
	if err != nil {
		return nil, &buhHTTPError{
			status:  http.StatusInternalServerError,
			message: "Не удалось сформировать запрос к API бухгалтерии.",
		}
	}
	req.SetBasicAuth(m.user, m.password)
	req.Header.Set("Accept", "application/json")

	resp, err := m.http.Do(req)
	if err != nil {
		return nil, &buhHTTPError{
			status:  http.StatusBadGateway,
			message: "Не удалось подключиться к API бухгалтерии: " + err.Error(),
		}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBodyBytes))
	if err != nil {
		return nil, &buhHTTPError{
			status:  http.StatusBadGateway,
			message: "Ошибка чтения ответа API бухгалтерии.",
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		outStatus := http.StatusBadGateway
		if resp.StatusCode == http.StatusBadRequest {
			outStatus = http.StatusBadRequest
		}
		return nil, &buhHTTPError{
			status:  outStatus,
			message: formatUpstreamError(resp.StatusCode, raw),
		}
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var items []upstreamAccount
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, &buhHTTPError{
				status:  http.StatusBadGateway,
				message: "Некорректный ответ API бухгалтерии при загрузке плана счетов.",
			}
		}
		return items, nil
	}

	var envelope struct {
		Items *[]upstreamAccount `json:"items"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil || envelope.Items == nil {
		return nil, &buhHTTPError{
			status:  http.StatusBadGateway,
			message: "Некорректный ответ API бухгалтерии при загрузке плана счетов.",
		}
	}
	return *envelope.Items, nil
}

func (m *Module) fetchUpstreamTurnovers(ctx context.Context, payload upstreamTurnoversRequest) ([]upstreamTurnoverRow, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, &buhHTTPError{
			status:  http.StatusInternalServerError,
			message: "Не удалось сформировать запрос к API бухгалтерии.",
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL+"/turnovers", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, &buhHTTPError{
			status:  http.StatusInternalServerError,
			message: "Не удалось сформировать запрос к API бухгалтерии.",
		}
	}
	req.SetBasicAuth(m.user, m.password)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.http.Do(req)
	if err != nil {
		return nil, &buhHTTPError{
			status:  http.StatusBadGateway,
			message: "Не удалось подключиться к API бухгалтерии: " + err.Error(),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		outStatus := http.StatusBadGateway
		if resp.StatusCode == http.StatusBadRequest {
			outStatus = http.StatusBadRequest
		}
		return nil, &buhHTTPError{
			status:  outStatus,
			message: formatUpstreamError(resp.StatusCode, raw),
		}
	}

	var envelope struct {
		Rows *[]upstreamTurnoverRow `json:"rows"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxUpstreamBodyBytes)).Decode(&envelope); err != nil || envelope.Rows == nil {
		return nil, &buhHTTPError{
			status:  http.StatusBadGateway,
			message: "Некорректный ответ API бухгалтерии при загрузке оборотов.",
		}
	}

	return *envelope.Rows, nil
}

func dedupeCodes(lists ...[]string) []string {
	result := make([]string, 0)
	seen := make(map[string]struct{})
	for _, list := range lists {
		for _, code := range list {
			if _, ok := seen[code]; !ok {
				seen[code] = struct{}{}
				result = append(result, code)
			}
		}
	}
	return result
}

func mapAccountInfo(codes []string, catalog map[string]financeAccountInfo) []financeAccountInfo {
	result := make([]financeAccountInfo, len(codes))
	for i, code := range codes {
		result[i] = catalog[code]
	}
	return result
}

func newSectionMatrix(weeks []targetWeek, accountCodes []string) sectionMatrix {
	m := make(sectionMatrix, len(weeks))
	for _, w := range weeks {
		byOrg := make(map[string]map[string]float64, len(financeBranches))
		for _, branch := range financeBranches {
			bucket := make(map[string]float64, len(accountCodes))
			for _, code := range accountCodes {
				bucket[code] = 0
			}
			byOrg[strings.ToLower(branch.UID)] = bucket
		}
		m[w.endDate] = byOrg
	}
	return m
}

// findRequestedAncestor ищет строго вышестоящего родителя code среди requested.
func findRequestedAncestor(code string, requested map[string]struct{}, catalog map[string]upstreamAccount) string {
	entry, ok := catalog[code]
	if !ok {
		return ""
	}
	cur := strings.TrimSpace(entry.ParentCode)
	visited := map[string]struct{}{code: {}}
	for cur != "" {
		if _, ok := requested[cur]; ok {
			return cur
		}
		if _, seen := visited[cur]; seen {
			break
		}
		visited[cur] = struct{}{}
		parentEntry, ok := catalog[cur]
		if !ok {
			break
		}
		cur = strings.TrimSpace(parentEntry.ParentCode)
	}
	return ""
}

// resolveRequestedAccount возвращает код счёта из запрошенного списка;
// если 1С вернула дочерний субсчёт отдельной строкой (при include_children: true),
// поднимается по parent_code до ближайшего запрошенного родителя.
func resolveRequestedAccount(code string, requested map[string]struct{}, catalog map[string]upstreamAccount) string {
	if _, ok := requested[code]; ok {
		return code
	}
	if ancestor := findRequestedAncestor(code, requested, catalog); ancestor != "" {
		return ancestor
	}
	return code
}

func addToMatrix(m sectionMatrix, sunday, orgKey, code string, delta float64) {
	byOrg, ok := m[sunday]
	if !ok {
		return
	}
	bucket, ok := byOrg[orgKey]
	if !ok {
		return
	}
	if _, ok := bucket[code]; !ok {
		return
	}
	bucket[code] += delta
}

func buildSection(
	orgMatrix map[string]map[string]float64,
	accountCodes []string,
	sectionSlug string,
	negativeWarningPrefix string,
) (financeSection, []string) {
	accountTotals := make(map[string]float64, len(accountCodes))
	for _, code := range accountCodes {
		accountTotals[code] = 0
	}

	rows := make([]financeSectionRow, 0, len(financeBranches))
	warnings := make([]string, 0)
	grandTotal := 0.0

	for _, branch := range financeBranches {
		orgKey := strings.ToLower(branch.UID)
		metricKey := branch.metricKey(sectionSlug)
		byAccount := make(map[string]float64, len(accountCodes))
		rowTotal := 0.0

		for _, code := range accountCodes {
			amount := round2(orgMatrix[orgKey][code])
			if amount < 0 {
				warnings = append(warnings, fmt.Sprintf(
					"%s: %s, счёт %s: %s руб.",
					negativeWarningPrefix,
					branch.Label,
					code,
					formatRuAmount(amount),
				))
			}

			byAccount[code] = amount
			rowTotal += amount
			accountTotals[code] += amount
		}

		rowTotal = round2(rowTotal)
		grandTotal += rowTotal

		rows = append(rows, financeSectionRow{
			Slug:      branch.Slug,
			MetricKey: metricKey,
			Label:     branch.Label,
			ByAccount: byAccount,
			Total:     rowTotal,
		})
	}

	for _, code := range accountCodes {
		accountTotals[code] = round2(accountTotals[code])
	}

	return financeSection{
		Rows:          rows,
		AccountTotals: accountTotals,
		GrandTotal:    round2(grandTotal),
	}, warnings
}

func round2(v float64) float64 {
	r := math.Round(v*100) / 100
	if r == 0 {
		return 0
	}
	return r
}

func formatRuAmount(v float64) string {
	neg := v < 0
	s := strconv.FormatFloat(math.Abs(v), 'f', 2, 64)
	intPart, fracPart, _ := strings.Cut(s, ".")

	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(intPart) % 3
	if rem > 0 {
		b.WriteString(intPart[:rem])
	}
	for i := rem; i < len(intPart); i += 3 {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(intPart[i : i+3])
	}
	b.WriteByte(',')
	b.WriteString(fracPart)
	return b.String()
}
