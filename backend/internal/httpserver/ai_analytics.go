package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type aiTransactionPayload struct {
	Text        string `json:"text"`
	RawInput    string `json:"raw_input"`
	ImageBase64 string `json:"image_base64"`
	ImageMime   string `json:"image_mime"`
	Merchant    string `json:"merchant"`
	Note        string `json:"note"`
	Amount      any    `json:"amount"`
	// Ping checks the URL and token only: no Gemini call, no draft.
	Ping bool `json:"ping"`
}

func (s *Server) registerAIAndAnalytics(mux *http.ServeMux) {
	mux.HandleFunc("POST /ai/extract-transaction", s.handleAIExtractTransaction)
	mux.HandleFunc("POST /ai/categorize-transaction", s.handleAICategorizeTransaction)

	mux.HandleFunc("GET /analytics/summary", s.handleAnalyticsSummary)
	mux.HandleFunc("GET /analytics/cashflow", s.handleAnalyticsCashflow)
	mux.HandleFunc("GET /analytics/spending-by-category", s.handleAnalyticsSpendingByCategory)
	mux.HandleFunc("GET /analytics/spending-by-tags", s.handleAnalyticsSpendingByTags)
	mux.HandleFunc("GET /analytics/wallet-balances", s.handleAnalyticsWalletBalances)
	mux.HandleFunc("GET /analytics/reimbursements", s.handleAnalyticsReimbursements)
}

func (s *Server) handleAIExtractTransaction(w http.ResponseWriter, r *http.Request) {
	var payload aiTransactionPayload
	if !decodeBodyLimit(w, r, &payload, maxImageBodyBytes) {
		return
	}
	if payload.Ping {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "ping": true})
		return
	}
	if s.db == nil {
		writeError(w, http.StatusServiceUnavailable, "database is not configured")
		return
	}
	input := firstNonBlank(payload.Text, payload.RawInput, payload.Note, payload.Merchant)
	if input == "" && strings.TrimSpace(payload.ImageBase64) != "" {
		input = "Ekstraksi transaksi dari foto struk belanja"
	}
	if input == "" {
		writeError(w, http.StatusBadRequest, "text, raw_input, or image_base64 is required")
		return
	}
	if _, err := s.ensureStarterWorkspace(r, userID(r)); err != nil {
		s.writeDBError(w, err)
		return
	}
	contextJSON, err := s.aiExtractionContext(r)
	if err != nil {
		s.writeDBError(w, err)
		return
	}
	if !s.enforceRate(w, r, aiExtractLimit) {
		return
	}
	prompt := aiExtractionPrompt(input, string(contextJSON))
	provider := "gemini"
	result, err := callGemini(r, prompt, payload.ImageBase64, payload.ImageMime)
	if err != nil {
		if isGeminiKeyMissing(err) && appEnv() == "development" {
			provider = "local_fallback"
			result = fallbackExtractTransaction(input)
		} else if isGeminiKeyMissing(err) {
			writeError(w, http.StatusServiceUnavailable, err.Error())
			return
		} else {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	transaction, err := s.createAITransactionDraft(r, input, result)
	if err != nil {
		if strings.Contains(err.Error(), "could not extract a positive amount") {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeDBError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"provider":    provider,
		"status":      "needs_review",
		"result":      result,
		"transaction": transaction,
	})
}

func (s *Server) createAITransactionDraft(r *http.Request, rawInput string, result any) (json.RawMessage, error) {
	extracted, _ := result.(map[string]any)
	extracted = unwrapTransactionResult(extracted)
	transactionType := normalizedTransactionType(stringFromAny(extracted["type"]))
	amount := amountFromExtraction(rawInput, extracted)
	if amount <= 0 {
		return nil, fmt.Errorf("could not extract a positive amount")
	}
	walletID, err := s.bestWalletID(r, stringFromAny(extracted["wallet_hint"]))
	if err != nil {
		return nil, err
	}
	var destinationWalletID *string
	categoryID := ""
	if transactionType == "transfer" {
		destHint := firstNonBlank(
			stringFromAny(extracted["destination_wallet_hint"]),
			stringFromAny(extracted["destination_hint"]),
			stringFromAny(extracted["destination_wallet"]),
			stringFromAny(extracted["merchant"]),
		)
		if destID, err := s.bestDestinationWalletID(r, walletID, destHint); err == nil && destID != "" {
			destinationWalletID = &destID
		} else {
			// If no secondary wallet is found, safely fallback to expense so the draft
			// can be saved in Inbox for review without violating the DB check constraint.
			transactionType = "expense"
			categoryID, _ = s.bestCategoryID(r, transactionType, stringFromAny(extracted["category_hint"]))
		}
	} else {
		categoryID, _ = s.bestCategoryID(r, transactionType, stringFromAny(extracted["category_hint"]))
	}
	transactionAt := time.Now().UTC().Format(time.RFC3339)
	if parsed := stringFromAny(extracted["transaction_at"]); parsed != "" {
		transactionAt = parsed
	}
	status := "needs_review"
	source := "ai"
	mode := "text"
	confidence := clampConfidence(floatFromAny(extracted["confidence"]))
	payload := transactionPayload{
		WalletID:            &walletID,
		DestinationWalletID: destinationWalletID,
		Type:                &transactionType,
		Status:              &status,
		TransactionAt:       &transactionAt,
		Merchant:            stringPointer(firstNonBlank(stringFromAny(extracted["merchant"]), fallbackMerchant(rawInput))),
		Amount:              &amount,
		CategoryID:          optionalStringPointer(categoryID),
		Note:                stringPointer(firstNonBlank(stringFromAny(extracted["note"]), rawInput)),
		InputSource:         &source,
		InputMode:           &mode,
		RawInput:            &rawInput,
		AIConfidence:        &confidence,
		IsReimbursement:     boolPointer(strings.Contains(strings.ToLower(rawInput), "reimburse")),
	}
	if payload.IsReimbursement != nil && *payload.IsReimbursement {
		reimbursementStatus := "receivable"
		payload.ReimbursementStatus = &reimbursementStatus
	}
	normalizeTransactionPayload(&payload)
	var transactionJSON json.RawMessage
	err = s.db.QueryRow(r.Context(), createTransactionSQL(), transactionArgs(userID(r), payload, transactionAt)...).Scan(&transactionJSON)
	return transactionJSON, err
}

func (s *Server) aiExtractionContext(r *http.Request) (json.RawMessage, error) {
	var payload json.RawMessage
	err := s.db.QueryRow(r.Context(), `
		select jsonb_build_object(
			'current_time', $2::timestamptz,
			'wallets', (
				select coalesce(jsonb_agg(jsonb_build_object(
					'id', w.id,
					'name', w.name,
					'category', w.category,
					'provider', w.provider
				) order by w.created_at), '[]'::jsonb)
				from wallets w
				where w.user_id = $1 and w.deleted_at is null
			),
			'categories', (
				select coalesce(jsonb_agg(jsonb_build_object(
					'id', c.id,
					'name', c.name,
					'type', c.type
				) order by c.type, c.name), '[]'::jsonb)
				from categories c
				where c.user_id = $1 and c.deleted_at is null
			)
		)
	`, userID(r), time.Now().UTC().Format(time.RFC3339)).Scan(&payload)
	return payload, err
}

func aiExtractionPrompt(input, contextJSON string) string {
	return `Extract one personal finance transaction from the raw text.
Return only compact JSON. No markdown.
Required keys: transaction_at, merchant, amount, type, wallet_hint, category_hint, note, confidence.
Use type income, expense, transfer, or adjustment. Prefer expense unless income or transfer is clear.
Use transaction_at as ISO 8601/RFC3339 string with timezone offset +07:00 (WIB) when date/time is explicit (e.g. "13 Agu 2026 19:34" -> "2026-08-13T19:34:00+07:00"). If date/time is not explicit, use the current_time from context.
For Indonesian Rupiah, parse dots as thousands separators and commas as decimal separators.
Examples: Rp8.000.000 = 8000000, Rp12.345,00 = 12345 (ignore the ,00 decimal suffix for IDR), 8k/8rb/8 ribu = 8000, 8jt/8 juta = 8000000, 8 miliar = 8000000000.
Return amount as a plain numeric IDR value (number), not cents and not a formatted string. Reference numbers (Nomor Referensi), transaction IDs, account numbers, or postal codes are NOT the transaction amount.
Use wallet_hint and category_hint from the provided workspace names when possible.
Context: ` + contextJSON + `
Raw text: ` + input
}

func unwrapTransactionResult(extracted map[string]any) map[string]any {
	if extracted == nil {
		return map[string]any{}
	}
	for _, key := range []string{"transaction", "draft", "result"} {
		if nested, ok := extracted[key].(map[string]any); ok {
			return nested
		}
	}
	return extracted
}

func (s *Server) bestWalletID(r *http.Request, hint string) (string, error) {
	var id string
	err := s.db.QueryRow(r.Context(), `
		select id::text
		from wallets
		where user_id = $1 and deleted_at is null
		order by
			case
				when lower(name) = lower($2) then 0
				when lower(coalesce(provider, '')) = lower($2) then 1
				else 2
			end,
			case when is_active then 0 else 1 end,
			created_at
		limit 1
	`, userID(r), strings.TrimSpace(hint)).Scan(&id)
	return id, err
}

func (s *Server) bestDestinationWalletID(r *http.Request, sourceWalletID string, hint string) (string, error) {
	var id string
	err := s.db.QueryRow(r.Context(), `
		select id::text
		from wallets
		where user_id = $1 and id <> $2::uuid and deleted_at is null
		order by
			case
				when lower(name) = lower($3) then 0
				when lower(coalesce(provider, '')) = lower($3) then 1
				when lower(name) like '%' || lower($3) || '%' and $3 <> '' then 2
				else 3
			end,
			case when is_active then 0 else 1 end,
			created_at
		limit 1
	`, userID(r), sourceWalletID, strings.TrimSpace(hint)).Scan(&id)
	return id, err
}

func (s *Server) bestCategoryID(r *http.Request, transactionType string, hint string) (string, error) {
	var id string
	err := s.db.QueryRow(r.Context(), `
		select id::text
		from categories
		where user_id = $1 and deleted_at is null and type = $2::category_type
		order by
			case
				when lower(name) = lower($3) then 0
				when lower(name) like '%' || lower($3) || '%' and $3 <> '' then 1
				when lower(name) like 'other%' then 3
				else 2
			end,
			name
		limit 1
	`, userID(r), transactionType, strings.TrimSpace(hint)).Scan(&id)
	return id, err
}

func normalizedTransactionType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "income", "expense", "transfer", "adjustment":
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return "expense"
	}
}

func stringFromAny(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case fmt.Stringer:
		return strings.TrimSpace(typed.String())
	default:
		return ""
	}
}

func floatFromAny(value any) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case json.Number:
		parsed, _ := typed.Float64()
		return parsed
	case string:
		cleaned := regexp.MustCompile(`[^0-9\.,-]`).ReplaceAllString(strings.TrimSpace(typed), "")
		if strings.Count(cleaned, ".") > 0 && strings.Count(cleaned, ",") > 0 {
			cleaned = strings.ReplaceAll(cleaned, ".", "")
			cleaned = strings.ReplaceAll(cleaned, ",", ".")
		} else if strings.Count(cleaned, ",") == 1 && len(cleaned)-strings.LastIndex(cleaned, ",") <= 3 {
			cleaned = strings.ReplaceAll(cleaned, ",", ".")
		} else {
			cleaned = strings.ReplaceAll(cleaned, ".", "")
			cleaned = strings.ReplaceAll(cleaned, ",", "")
		}
		parsed, _ := strconv.ParseFloat(cleaned, 64)
		return parsed
	default:
		return 0
	}
}

func amountFromExtraction(rawInput string, extracted map[string]any) float64 {
	extractedAmount := floatFromAny(extracted["amount"])
	if extractedAmount <= 0 {
		extractedAmount = floatFromAny(extracted["value"])
	}
	if extractedAmount <= 0 {
		extractedAmount = floatFromAny(extracted["amount_value"])
	}
	if extractedAmount > 0 {
		return extractedAmount
	}
	return amountFromText(rawInput)
}

func amountFromText(input string) float64 {
	pattern := regexp.MustCompile(`(?i)\b(rp\.?|idr\s*)?([0-9][0-9\.\,]*)(\s*(k|rb|ribu|jt|juta|miliar|milyar|billion|bn)\b)?`)
	matches := pattern.FindAllStringSubmatch(strings.ToLower(input), -1)
	bestAmount := float64(0)
	bestScore := -1
	for _, match := range matches {
		rawNum := strings.TrimSpace(match[2])
		hasCurrency := strings.TrimSpace(match[1]) != ""
		hasUnit := strings.TrimSpace(match[4]) != ""

		if !hasCurrency && !hasUnit {
			if len(rawNum) > 7 && !strings.ContainsAny(rawNum, ".,") {
				continue
			}
		}

		value := floatFromAny(rawNum)
		if value <= 0 {
			continue
		}
		multiplier := amountMultiplier(match[4])
		amount := value * multiplier
		if !hasCurrency && !hasUnit && amount < 1000 {
			continue
		}
		score := 0
		if hasCurrency {
			score += 10
		}
		if hasUnit {
			score += 8
		}
		if amount >= 1000 {
			score += 1
		}
		if score > bestScore || (score == bestScore && amount > bestAmount) {
			bestScore = score
			bestAmount = amount
		}
	}
	return bestAmount
}

func amountMultiplier(unit string) float64 {
	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "k", "rb", "ribu":
		return 1000
	case "jt", "juta":
		return 1000000
	case "miliar", "milyar", "billion", "bn":
		return 1000000000
	default:
		return 1
	}
}

func clampConfidence(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}

func stringPointer(value string) *string {
	return &value
}

func optionalStringPointer(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return &value
}

func boolPointer(value bool) *bool {
	return &value
}

func (s *Server) handleAICategorizeTransaction(w http.ResponseWriter, r *http.Request) {
	var payload aiTransactionPayload
	if !decodeBody(w, r, &payload) {
		return
	}
	input := strings.ToLower(firstNonBlank(payload.Text, payload.RawInput, payload.Note, payload.Merchant))
	if input == "" {
		writeError(w, http.StatusBadRequest, "text, raw_input, merchant, or note is required")
		return
	}
	if category := ruleBasedCategory(input); category != "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"strategy":   "rule_based",
			"category":   category,
			"confidence": 0.8,
		})
		return
	}
	if !s.enforceRate(w, r, aiCategorizeLimit) {
		return
	}
	prompt := `Categorize this personal finance transaction. Return only compact JSON with keys: category, type, confidence, reason. Transaction: ` + input
	result, err := callGemini(r, prompt, "", "")
	if err != nil {
		if isGeminiKeyMissing(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"strategy":   "fallback",
				"category":   "Uncategorized",
				"status":     "needs_review",
				"confidence": 0,
			})
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"strategy": "gemini",
		"result":   result,
	})
}

func (s *Server) handleAnalyticsSummary(w http.ResponseWriter, r *http.Request) {
	from, to := dateRange(r, s.requestLocation(r))
	// Spending comes from spending_entries (expenses that are not reimbursement claims, plus
	// transfer admin fees), the same definition budgets use.
	s.writeQueryJSON(w, r, http.StatusOK, `
		with moved as (
			select
				coalesce(sum(amount) filter (where type = 'income' and not is_reimbursement_payment(related_transaction_id)), 0) as income,
				coalesce(sum(amount) filter (where type = 'transfer'), 0) as transfer
			from transactions
			where user_id = $1 and deleted_at is null and status = 'approved' and transaction_at >= $2 and transaction_at < $3
		), spent as (
			select
				coalesce(sum(amount) filter (where status = 'approved'), 0) as approved,
				coalesce(sum(amount) filter (where status in ('approved', 'pending')), 0) as forecast
			from spending_entries
			where user_id = $1 and transaction_at >= $2 and transaction_at < $3
		), forecast_income as (
			select coalesce(sum(amount), 0) as income
			from transactions
			where user_id = $1 and deleted_at is null and status in ('approved', 'pending') and type = 'income' and not is_reimbursement_payment(related_transaction_id) and transaction_at >= $2 and transaction_at < $3
		)
		select jsonb_build_object(
			'period', jsonb_build_object('from', $2::timestamptz, 'to', $3::timestamptz),
			'basis', 'approved_only',
			'income', moved.income,
			'expense', spent.approved,
			'transfer', moved.transfer,
			'net_cashflow', moved.income - spent.approved,
			'inbox', (
				select jsonb_build_object(
					'basis', 'pending_plus_needs_review',
					'count', count(*),
					'amount', coalesce(sum(amount), 0)
				)
				from transactions
				where user_id = $1 and deleted_at is null and status in ('pending', 'needs_review')
			),
			'forecast', jsonb_build_object(
				'basis', 'approved_plus_pending',
				'income', forecast_income.income,
				'expense', spent.forecast
			)
		)
		from moved, spent, forecast_income
	`, userID(r), from, to)
}

func (s *Server) handleAnalyticsCashflow(w http.ResponseWriter, r *http.Request) {
	loc := s.requestLocation(r)
	from, to := dateRange(r, loc)
	// Days are calendar days in the user's timezone.
	s.writeQueryJSON(w, r, http.StatusOK, `
		select coalesce(jsonb_agg(row order by day), '[]'::jsonb)
		from (
			select day, sum(income) as income, sum(expense) as expense, 'approved_only' as basis
			from (
				select (transaction_at at time zone $4)::date as day, amount as income, 0::numeric as expense
				from transactions
				where user_id = $1 and deleted_at is null and status = 'approved' and type = 'income' and not is_reimbursement_payment(related_transaction_id) and transaction_at >= $2 and transaction_at < $3
				union all
				select (transaction_at at time zone $4)::date, 0, amount
				from spending_entries
				where user_id = $1 and status = 'approved' and transaction_at >= $2 and transaction_at < $3
			) lines
			group by day
		) row
	`, userID(r), from, to, loc.String())
}

func (s *Server) handleAnalyticsSpendingByCategory(w http.ResponseWriter, r *http.Request) {
	from, to := dateRange(r, s.requestLocation(r))
	s.writeQueryJSON(w, r, http.StatusOK, `
		select coalesce(jsonb_agg(row order by amount desc), '[]'::jsonb)
		from (
			select c.id, c.name, sum(e.amount) as amount, 'approved_only' as basis
			from spending_entries e
			left join categories c on c.id = e.category_id
			where e.user_id = $1 and e.status = 'approved' and e.transaction_at >= $2 and e.transaction_at < $3
			group by c.id, c.name
		) row
	`, userID(r), from, to)
}

func (s *Server) handleAnalyticsSpendingByTags(w http.ResponseWriter, r *http.Request) {
	from, to := dateRange(r, s.requestLocation(r))
	s.writeQueryJSON(w, r, http.StatusOK, `
		select coalesce(jsonb_agg(row order by amount desc), '[]'::jsonb)
		from (
			select tags.id, tags.name, sum(t.amount) as amount, 'approved_only' as basis
			from transactions t
			join transaction_tags tt on tt.transaction_id = t.id and tt.deleted_at is null
			join tags on tags.id = tt.tag_id and tags.deleted_at is null
			where t.user_id = $1 and t.deleted_at is null and t.status = 'approved' and t.type = 'expense' and t.transaction_at >= $2 and t.transaction_at < $3
			group by tags.id, tags.name
		) row
	`, userID(r), from, to)
}

func (s *Server) handleAnalyticsWalletBalances(w http.ResponseWriter, r *http.Request) {
	s.writeQueryJSON(w, r, http.StatusOK, `
		select coalesce(jsonb_agg(to_jsonb(wb) order by wb.name), '[]'::jsonb)
		from wallet_balances wb
		where wb.user_id = $1
	`, userID(r))
}

func (s *Server) handleAnalyticsReimbursements(w http.ResponseWriter, r *http.Request) {
	s.writeQueryJSON(w, r, http.StatusOK, `
		select jsonb_build_object(
			'basis', 'approved_only',
			'items', coalesce(jsonb_agg(to_jsonb(t) || jsonb_build_object('claimed', rc.claimed, 'received', rc.received, 'outstanding', rc.outstanding) order by t.transaction_at desc), '[]'::jsonb),
			'total_receivable', coalesce(sum(rc.outstanding), 0),
			'total_reimbursed', coalesce(sum(case when rc.status = 'reimbursed' then greatest(rc.received, rc.claimed) else rc.received end) filter (where rc.status <> 'ignored'), 0)
		)
		from transactions t
		join reimbursement_claims rc on rc.id = t.id
		where t.user_id = $1 and t.status = 'approved'
	`, userID(r))
}

func callGemini(r *http.Request, prompt string, imageBase64 string, imageMime string) (any, error) {
	apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	if apiKey == "" {
		return nil, fmt.Errorf("GEMINI_API_KEY is not configured")
	}

	parts := make([]map[string]any, 0, 2)
	if strings.TrimSpace(imageBase64) != "" {
		mime := strings.TrimSpace(imageMime)
		if mime == "" {
			mime = "image/jpeg"
		}
		parts = append(parts, map[string]any{
			"inline_data": map[string]string{
				"mime_type": mime,
				"data":      strings.TrimSpace(imageBase64),
			},
		})
	}
	parts = append(parts, map[string]any{"text": prompt})

	requestBody := map[string]any{
		"contents": []map[string]any{
			{"parts": parts},
		},
		"generationConfig": map[string]any{
			"temperature":      0.1,
			"responseMimeType": "application/json",
		},
	}
	body, _ := json.Marshal(requestBody)
	model := strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
	model = strings.TrimPrefix(model, "models/")
	if model == "" {
		model = "gemini-2.5-flash"
	}
	urlStr := "https://generativelanguage.googleapis.com/v1beta/models/" + model + ":generateContent"
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-goog-api-key", apiKey)
	client := &http.Client{Timeout: 45 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	responseBody, _ := io.ReadAll(response.Body)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("gemini request failed with status %d: %s", response.StatusCode, strings.TrimSpace(string(responseBody)))
	}
	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(responseBody, &parsed); err != nil {
		return nil, err
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return nil, fmt.Errorf("gemini returned no content")
	}
	return parseGeminiJSON(parsed.Candidates[0].Content.Parts[0].Text), nil
}

func parseGeminiJSON(value string) any {
	cleaned := strings.TrimSpace(value)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)
	var parsed any
	if err := json.Unmarshal([]byte(cleaned), &parsed); err == nil {
		return parsed
	}
	return map[string]any{"raw_text": strings.TrimSpace(value)}
}

func isGeminiKeyMissing(err error) bool {
	return err != nil && strings.Contains(err.Error(), "GEMINI_API_KEY is not configured")
}

func fallbackExtractTransaction(input string) map[string]any {
	lower := strings.ToLower(input)
	amount := fallbackAmount(lower)
	transactionType := "expense"
	if strings.Contains(lower, "gaji") || strings.Contains(lower, "salary") || strings.Contains(lower, "income") {
		transactionType = "income"
	}
	return map[string]any{
		"transaction_at": time.Now().UTC().Format(time.RFC3339),
		"merchant":       fallbackMerchant(input),
		"amount":         amount,
		"type":           transactionType,
		"category_hint":  ruleBasedCategory(lower),
		"note":           input,
		"confidence":     0.25,
	}
}

func fallbackAmount(input string) float64 {
	return amountFromText(input)
}

func fallbackMerchant(input string) string {
	words := strings.Fields(input)
	if len(words) == 0 {
		return ""
	}
	if len(words) > 3 {
		words = words[:3]
	}
	return strings.Join(words, " ")
}

func ruleBasedCategory(input string) string {
	rules := map[string]string{
		"food": "Food", "makan": "Food", "kopi": "Food", "coffee": "Food", "restaurant": "Food",
		"gojek": "Transport", "grab": "Transport", "parkir": "Transport", "gas": "Gas", "bensin": "Gas",
		"subscription": "Subscription", "netflix": "Subscription", "spotify": "Subscription",
		"pln": "Bills", "internet": "Bills", "listrik": "Bills",
		"salary": "Salary", "gaji": "Salary", "freelance": "Freelance",
		"reimburse": "Reimbursement", "reimbursement": "Reimbursement",
	}
	for keyword, category := range rules {
		if strings.Contains(input, keyword) {
			return category
		}
	}
	return ""
}

// dateRange reads ?from= and ?to= (YYYY-MM-DD in the user's timezone, or RFC3339) and
// returns a half-open [from, to) range. Without them it covers the current month in loc.
// A date-only or midnight "to" is inclusive of that whole day.
func dateRange(r *http.Request, loc *time.Location) (string, string) {
	now := time.Now().In(loc)
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
	to := from.AddDate(0, 1, 0)
	if value := r.URL.Query().Get("from"); value != "" {
		if parsed, err := time.Parse(time.RFC3339, value); err == nil {
			from = parsed
		} else if parsed, err := localDay(value, loc); err == nil {
			from = parsed
		}
	}
	if value := r.URL.Query().Get("to"); value != "" {
		if parsed, err := time.Parse(time.RFC3339, value); err == nil {
			if parsed.Hour() == 0 && parsed.Minute() == 0 && parsed.Second() == 0 {
				to = parsed.AddDate(0, 0, 1)
			} else {
				to = parsed
			}
		} else if parsed, err := localDay(value, loc); err == nil {
			to = parsed.AddDate(0, 0, 1)
		}
	}
	return from.Format(time.RFC3339), to.Format(time.RFC3339)
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
