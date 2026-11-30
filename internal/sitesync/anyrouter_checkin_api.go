package sitesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/suprelory/octopus-plus/internal/model"
)

const anyRouterCheckinPath = "/api/user/checkin"

var errAnyRouterDuplicate = errors.New("already checked in today")

// Keep IDs and quota as JSON numbers until their integer or decimal type is verified.
func decodeAnyRouterCheckinResponse(status int, headers http.Header, body []byte) (map[string]any, error) {
	if IsCloudflareProtectionResponse(status, headers, body) {
		return nil, wrapCloudflareProtectionError(newCloudflareProtectionError(status, headers))
	}
	var payload map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	valid := json.Valid(body) && decoder.Decode(&payload) == nil
	key, _ := payload["message_key"].(string)
	if key == "" {
		key, _ = payload["message"].(string)
	}
	var authMessage string
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "auth.access_token_invalid":
		authMessage = "AnyRouter Access Token 无效"
	case "auth.user_id_not_provided", "auth.user_id_format_error", "auth.user_id_mismatch":
		authMessage = "AnyRouter Platform User ID 缺失或与令牌不匹配"
	}
	if status < 200 || status >= 300 {
		if status == http.StatusForbidden && payload["code"] == "access_token_scope_denied" {
			return nil, newSiteHTTPError(status, "AnyRouter Access Token 缺少所需权限")
		}
		if authMessage != "" {
			return nil, newSiteHTTPError(status, authMessage)
		}
		// Account-specific errors must not be interpreted as an absent endpoint.
		if status == http.StatusNotFound && (strings.EqualFold(key, "not found") || strings.EqualFold(strings.TrimSpace(string(body)), "404 page not found")) {
			return nil, newSiteHTTPError(status, "not found")
		}
		return nil, newSiteHTTPError(status, "AnyRouter HTTP "+strconv.Itoa(status))
	}
	success, ok := payload["success"].(bool)
	if !valid || !ok {
		return nil, wrapSiteDecodeError("AnyRouter 响应缺少布尔字段 success", nil)
	}
	if authMessage != "" {
		return nil, newSiteBusinessError(authMessage)
	}
	if !success {
		if strings.Contains(strings.ToLower(key), "turnstile") {
			return nil, newSiteBusinessError("AnyRouter 要求完成 Turnstile 验证")
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "already checked in today":
			return nil, errAnyRouterDuplicate
		case "check-in feature is not enabled":
			return nil, newSiteBusinessError("签到功能未启用")
		}
		return nil, newSiteBusinessError("AnyRouter 拒绝了请求")
	}
	return payload, nil
}

func anyRouterCheckinRequest(ctx context.Context, site *model.Site, credentials *model.SiteAccount, token, method, path string) (map[string]any, error) {
	var headers map[string]string
	if token != "" {
		headers = map[string]string{"Authorization": "Bearer " + token, "New-Api-User": strconv.Itoa(*credentials.PlatformUserID)}
	}
	payload, _, err := anyRouterRequestJSONWithCookies(ctx, site, method, buildSiteURL(site.BaseURL, path), nil, headers, credentials)
	return payload, err
}

func anyRouterInteger(v any) *int64 {
	n, ok := v.(json.Number)
	if !ok {
		return nil
	}
	i, err := n.Int64()
	if err != nil {
		return nil
	}
	return &i
}

func anyRouterCheckinProfile(ctx context.Context, site *model.Site, account *model.SiteAccount, token string) (map[string]any, error) {
	payload, err := anyRouterCheckinRequest(ctx, site, account, token, http.MethodGet, "/api/user/self")
	if err != nil {
		return nil, err
	}
	data, _ := payload["data"].(map[string]any)
	id := anyRouterInteger(data["id"])
	if id == nil || *id != int64(*account.PlatformUserID) {
		return nil, newSiteBusinessError("AnyRouter 资料中的用户 ID 与配置不一致")
	}
	return data, nil
}

type anyRouterRecord struct {
	day   string
	quota *int64
}

func parseAnyRouterRecord(value any) (*anyRouterRecord, error) {
	data, _ := value.(map[string]any)
	day, _ := data["checkin_date"].(string)
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return nil, wrapSiteDecodeError("AnyRouter 签到记录缺少有效的 checkin_date", nil)
	}
	quota := anyRouterInteger(data["quota_awarded"])
	if quota == nil && data["quota_awarded"] != nil {
		return nil, wrapSiteDecodeError("AnyRouter 的 quota_awarded 必须为整数", nil)
	}
	return &anyRouterRecord{day: day, quota: quota}, nil
}

func anyRouterMonthlyRecord(ctx context.Context, site *model.Site, account *model.SiteAccount, token, day string) (*anyRouterRecord, error) {
	date, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return nil, err
	}
	loc := resolveSiteCheckinWindow(site).location
	startedToday := time.Now().In(loc).Format(time.DateOnly) == day
	payload, err := anyRouterCheckinRequest(ctx, site, account, token, http.MethodGet, anyRouterCheckinPath+"?month="+date.Format("2006-01"))
	if err != nil {
		return nil, err
	}
	data, _ := payload["data"].(map[string]any)
	stats, _ := data["stats"].(map[string]any)
	today, hasToday := stats["checked_in_today"].(bool)
	records, hasRecords := stats["records"].([]any)
	if !hasToday || !hasRecords {
		return nil, wrapSiteDecodeError("AnyRouter 月记录缺少 checked_in_today 或 records", nil)
	}
	var match *anyRouterRecord
	for _, value := range records {
		record, err := parseAnyRouterRecord(value)
		if err != nil {
			return nil, err
		}
		if record.day == day {
			match = record
		}
	}
	current := startedToday && time.Now().In(loc).Format(time.DateOnly) == day
	if flat, exists := data["checked_in"]; exists {
		checked, ok := flat.(bool)
		if !ok || current && (checked != today || !checked && match != nil) {
			return nil, wrapSiteDecodeError("AnyRouter 当日状态与月记录不一致", nil)
		}
	}
	if current && today && match == nil {
		return nil, wrapSiteDecodeError("AnyRouter 显示今日已签，但月记录缺少目标日期", nil)
	}
	return match, nil
}

func anyRouterCheckinRate(ctx context.Context, site *model.Site, account *model.SiteAccount) *big.Rat {
	session := anyRouterSessionFromContext(ctx, site, account)
	if session.quotaRate != nil {
		return session.quotaRate
	}
	rate := big.NewRat(siteBalanceQuotaPerUSD, 1)
	payload, err := anyRouterCheckinRequest(ctx, site, account, "", http.MethodGet, "/api/status")
	if err == nil {
		n := nestedValue(payload, "data", "quota_per_unit")
		raw := jsonString(n)
		if number, ok := n.(json.Number); ok {
			raw = number.String()
		}
		if scale, ok := balanceJSONNumber(n); ok && scale > 0 && len(raw) <= 1024 {
			if published, valid := new(big.Rat).SetString(raw); valid && published.Sign() > 0 {
				rate = published
			}
		}
	}
	session.quotaRate = rate
	return rate
}

func anyRouterRewardUSD(quota int64, rate *big.Rat) string {
	scale, _ := rate.Float64()
	amount := new(big.Rat).Quo(big.NewRat(quota, 1), rate)
	usd := amount.FloatString(max(6, int(math.Ceil(math.Log10(scale)))))
	return strings.TrimRight(strings.TrimRight(usd, "0"), ".")
}
