package buh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"go_external_api_document_flow/internal/platform/httpx"
)

type mechanicsSummaryRequestRaw struct {
	DateFrom           string          `json:"dateFrom"`
	DateTo             string          `json:"dateTo"`
	FuelAccounts       json.RawMessage `json:"fuelAccounts"`
	LubricantsAccounts json.RawMessage `json:"lubricantsAccounts"`
}

type mechanicsSummaryInput struct {
	dateFrom           string
	dateTo             string
	startMonday        time.Time
	endMonday          time.Time
	fuelAccounts       []string
	lubricantsAccounts []string
}

type mechanicsWeekSummary struct {
	StartDate  string         `json:"startDate"`
	EndDate    string         `json:"endDate"`
	ISOYear    int            `json:"isoYear"`
	ISOWeek    int            `json:"isoWeek"`
	Fuel       financeSection `json:"fuel"`
	Lubricants financeSection `json:"lubricants"`
	Warnings   []string       `json:"warnings"`
}

type mechanicsSummaryResponse struct {
	DateFrom           string               `json:"dateFrom"`
	DateTo             string               `json:"dateTo"`
	FuelAccounts       []financeAccountInfo `json:"fuelAccounts"`
	LubricantsAccounts []financeAccountInfo `json:"lubricantsAccounts"`
	Branches           []financeBranchMeta  `json:"branches"`
	Weeks              []mechanicsWeekSummary `json:"weeks"`
	Warnings           []string             `json:"warnings"`
}

func (m *Module) handleMechanicsSummary(w http.ResponseWriter, r *http.Request) {
	if !m.isConfigured() {
		httpx.WriteError(w, http.StatusServiceUnavailable, unconfiguredMessage)
		return
	}

	input, err := parseMechanicsSummaryInput(r)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	summary, err := m.calculateMechanicsSummary(r.Context(), input)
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

func parseMechanicsSummaryInput(r *http.Request) (*mechanicsSummaryInput, error) {
	var raw mechanicsSummaryRequestRaw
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

	fuelAccounts, err := parseAccountList(raw.FuelAccounts, "расходов на топливо")
	if err != nil {
		return nil, err
	}
	lubricantsAccounts, err := parseAccountList(raw.LubricantsAccounts, "расходов на ГСМ")
	if err != nil {
		return nil, err
	}

	return &mechanicsSummaryInput{
		dateFrom:           dateFrom,
		dateTo:             dateTo,
		startMonday:        startMonday,
		endMonday:          endMonday,
		fuelAccounts:       fuelAccounts,
		lubricantsAccounts: lubricantsAccounts,
	}, nil
}

func (m *Module) calculateMechanicsSummary(ctx context.Context, input *mechanicsSummaryInput) (*mechanicsSummaryResponse, error) {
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

	allRequestedCodes := dedupeCodes(input.fuelAccounts, input.lubricantsAccounts)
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
		if entry.HasChildren {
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

	targetWeeks := make([]targetWeek, 0)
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

	groupBy := "day"
	if len(targetWeeks) == 1 {
		groupBy = "total"
	}

	turnoverRows, err := m.fetchUpstreamTurnovers(ctx, upstreamTurnoversRequest{
		Organizations:   orgUIDs,
		Accounts:        allRequestedCodes,
		DateFrom:        firstMonday,
		DateTo:          lastSunday,
		GroupBy:         groupBy,
		IncludeChildren: false,
	})
	if err != nil {
		return nil, err
	}

	fuelMatrix := newSectionMatrix(targetWeeks, input.fuelAccounts)
	lubricantsMatrix := newSectionMatrix(targetWeeks, input.lubricantsAccounts)

	for _, row := range turnoverRows {
		periodEnd := strings.TrimSpace(row.PeriodEnd)
		if len(periodEnd) > 10 {
			periodEnd = periodEnd[:10]
		}
		weekSunday, ok := dayToSunday[periodEnd]
		if !ok {
			continue
		}
		orgKey := strings.ToLower(strings.TrimSpace(row.Organization))
		code := strings.TrimSpace(row.Account)

		addToMatrix(fuelMatrix, weekSunday, orgKey, code, row.TurnoverDt)
		addToMatrix(lubricantsMatrix, weekSunday, orgKey, code, row.TurnoverKt)
	}

	branchesMeta := make([]financeBranchMeta, len(financeBranches))
	for i, branch := range financeBranches {
		branchesMeta[i] = financeBranchMeta{
			Slug:  branch.Slug,
			Label: branch.Label,
		}
	}

	weeksPayload := make([]mechanicsWeekSummary, 0, len(targetWeeks))
	for _, target := range targetWeeks {
		sunday := target.endDate

		fuelSection, fuelWarn := buildSection(
			fuelMatrix[sunday],
			input.fuelAccounts,
			"fuel_cost",
			"Отрицательный оборот по дебету (поступление топлива на склад)",
		)
		for i := range fuelSection.Rows {
			fuelSection.Rows[i].MetricKey = "mechanic_fuel_cost_" + fuelSection.Rows[i].Slug
		}

		lubricantsSection, lubricantsWarn := buildSection(
			lubricantsMatrix[sunday],
			input.lubricantsAccounts,
			"lubricants_cost",
			"Отрицательный оборот по кредиту (расходы на ГСМ)",
		)
		for i := range lubricantsSection.Rows {
			lubricantsSection.Rows[i].MetricKey = "mechanic_lubricants_cost_" + lubricantsSection.Rows[i].Slug
		}

		weekWarnings := make([]string, 0, len(fuelWarn)+len(lubricantsWarn))
		weekWarnings = append(weekWarnings, fuelWarn...)
		weekWarnings = append(weekWarnings, lubricantsWarn...)

		weeksPayload = append(weeksPayload, mechanicsWeekSummary{
			StartDate:  target.startDate,
			EndDate:    target.endDate,
			ISOYear:    target.isoYear,
			ISOWeek:    target.isoWeek,
			Fuel:       fuelSection,
			Lubricants: lubricantsSection,
			Warnings:   weekWarnings,
		})
	}

	return &mechanicsSummaryResponse{
		DateFrom:           input.dateFrom,
		DateTo:             input.dateTo,
		FuelAccounts:       mapAccountInfo(input.fuelAccounts, catalogMeta),
		LubricantsAccounts: mapAccountInfo(input.lubricantsAccounts, catalogMeta),
		Branches:           branchesMeta,
		Weeks:              weeksPayload,
		Warnings:           globalWarnings,
	}, nil
}
