package sitesync

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/suprelory/octopus-plus/internal/apperror"
	"github.com/suprelory/octopus-plus/internal/db"
	"github.com/suprelory/octopus-plus/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func checkinAnyRouter(ctx context.Context, site *model.Site, owner, credentials *model.SiteAccount) (*model.SiteCheckinResult, string, error) {
	token, err := credentials.AnyRouterCheckinToken()
	if err != nil {
		return nil, "", err
	}
	ctx = withAnyRouterSession(ctx, site, credentials)
	anyRouterSessionFromContext(ctx, site, credentials).tokenOnly = true
	proof := &model.AnyRouterCheckinProof{UserID: *credentials.PlatformUserID, CredentialVersion: credentials.CredentialVersion}
	w, err := beginStatusCheckin(ctx, site, owner, time.Hour, proof)
	if err != nil {
		return nil, token, err
	}
	stopped := statusCheckinStopResult(site, owner, w, time.Now())
	if w.Finished {
		stopped, err = replayStatusCheckin(ctx, site, owner, w)
		if err != nil || !(isManualStatusCheckin(ctx) && w.Submitted && w.Status == model.SiteExecutionStatusFailed) {
			return stopped, token, err
		}
	}
	result := &model.SiteCheckinResult{Workflow: w, LogID: w.LogID, SkipBalanceReward: true}
	fail := func(err error) (*model.SiteCheckinResult, string, error) {
		result.Status, result.Reason, result.Message = model.SiteExecutionStatusFailed, string(siteBatchReason(sanitizeSiteError(err))), apperror.Message(err)
		return result, token, err
	}
	if w.AnyRouter == nil || w.AnyRouter.UserID != proof.UserID || w.Fingerprint != checkinWorkflowFingerprint(site, owner) {
		return fail(newSiteBusinessError("待核对的 AnyRouter 签到属于另一站点或账号"))
	}
	if stopped != nil && !(isManualStatusCheckin(ctx) && w.Submitted) {
		return stopped, token, nil
	}
	pending := func(detail string) (*model.SiteCheckinResult, string, error) {
		if stopped != nil {
			return stopped, token, nil
		}
		result.Status, result.Reason = model.SiteExecutionStatusPending, "pending_confirmation"
		result.Message = "等待核对 " + w.Date + " 的签到记录：" + detail
		return result, token, nil
	}
	readFailure := func(err error) (*model.SiteCheckinResult, string, error) {
		status := siteErrorStatusCode(err)
		var networkError net.Error
		if status == http.StatusTooManyRequests || status >= 500 || errors.As(err, &networkError) || errors.Is(err, context.Canceled) ||
			(w.Submitted && (apperror.IsCode(err, CodeSiteUpstreamDecodeFailed) || IsCloudflareProtectionError(err))) {
			return pending(apperror.Message(err))
		}
		return fail(err)
	}
	if _, err := anyRouterCheckinProfile(ctx, site, credentials, token); err != nil {
		return readFailure(err)
	}
	record, err := anyRouterMonthlyRecord(ctx, site, credentials, token, w.Date)
	if err != nil {
		if !w.Submitted && isUnsupportedCheckinError(err) {
			unsupported := newUnsupportedCheckinResult("")
			unsupported.Workflow = w
			return unsupported, token, nil
		}
		return readFailure(err)
	}
	if record == nil && !w.Submitted {
		if err := reserveAnyRouterCheckin(ctx, site, owner, credentials, w); err != nil {
			return pending(err.Error())
		}
		w.Submitted = true
		payload, submitErr := anyRouterCheckinRequest(ctx, site, credentials, token, http.MethodPost, anyRouterCheckinPath)
		old, _ := json.Marshal(w)
		if submitErr == nil {
			receipt, receiptErr := parseAnyRouterRecord(payload["data"])
			if receiptErr == nil && receipt.day == w.Date {
				w.AnyRouter.ReceiptQuota = receipt.quota
			}
		} else if errors.Is(submitErr, errAnyRouterDuplicate) && time.Now().In(resolveSiteCheckinWindow(site).location).Format(time.DateOnly) == w.Date {
			w.AnyRouter.Duplicate = true
		}
		if w.AnyRouter.ReceiptQuota != nil || w.AnyRouter.Duplicate {
			// Persist the receipt before another network call. A crash before this
			// write still leaves a read-only reservation, with no credit for a new sign-in.
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			saved := db.GetDB().WithContext(saveCtx).Model(&model.SiteAccount{}).Where("id = ? AND checkin_pending = ?", owner.ID, string(old)).
				Select("checkin_pending").Updates(&model.SiteAccount{CheckinPending: w})
			cancel()
			if saved.Error != nil || saved.RowsAffected != 1 {
				return pending("提交记录已变更，稍后核对月记录")
			}
		}
		record, err = anyRouterMonthlyRecord(ctx, site, credentials, token, w.Date)
		if err != nil {
			return readFailure(err)
		}
		if record == nil && submitErr != nil && !errors.Is(submitErr, errAnyRouterDuplicate) {
			if isUnsupportedCheckinError(submitErr) {
				unsupported := newUnsupportedCheckinResult("")
				unsupported.Workflow = w
				return unsupported, token, nil
			}
			if apperror.IsCode(submitErr, CodeSiteUpstreamBusinessError) || siteErrorStatusCode(submitErr) == http.StatusForbidden || siteErrorStatusCode(submitErr) == http.StatusUnauthorized {
				return fail(submitErr)
			}
			return pending(apperror.Message(submitErr))
		}
	}
	if record == nil {
		return pending("月记录尚未出现目标日期")
	}
	accepted := false
	if w.AnyRouter.ReceiptQuota != nil && w.AnyRouter.CredentialVersion == credentials.CredentialVersion {
		// An edit may have happened during the POST or the confirmation read.
		var matching int64
		err := db.GetDB().WithContext(ctx).Model(&model.SiteAccount{}).
			Where("id = ? AND credential_version = ? AND platform_user_id = ?", credentials.ID, w.AnyRouter.CredentialVersion, w.AnyRouter.UserID).Count(&matching).Error
		if err != nil {
			return pending("待核对提交凭据版本")
		}
		accepted = matching == 1
	}
	result.Status, result.CapabilityEvidence = model.SiteExecutionStatusSuccess, model.SiteCheckinSupportSupported
	result.QuotaAwarded = record.quota
	switch {
	case !w.Submitted || w.AnyRouter.Duplicate:
		result.Reason, result.Message = model.SiteCheckinReasonAlreadyCheckedIn, w.Date+" 已签到"
	case accepted:
		result.Reason, result.Message = model.SiteCheckinReasonCheckedIn, w.Date+" 签到成功，已核对月记录"
		if result.QuotaAwarded == nil {
			result.QuotaAwarded = w.AnyRouter.ReceiptQuota
		}
	default:
		result.Reason, result.Message = model.SiteCheckinReasonConfirmed, w.Date+" 已查到签到记录，缺少对应的新签回执"
	}
	if quota := result.QuotaAwarded; quota != nil {
		if *quota == 0 {
			result.Reward = "0"
		} else {
			result.Reward = anyRouterRewardUSD(*quota, anyRouterCheckinRate(ctx, site, credentials))
		}
	}
	return result, token, nil
}

func reserveAnyRouterCheckin(ctx context.Context, site *model.Site, owner, credentials *model.SiteAccount, w *model.SiteCheckinPending) error {
	return db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var currentSite model.Site
		var currentOwner model.SiteAccount
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&currentSite, site.ID).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&currentOwner, owner.ID).Error; err != nil {
			return err
		}
		scheduled := ctx.Value(checkinTriggerKey{}) == SiteBatchTriggerScheduled
		if !currentSite.Enabled || currentSite.Archived || currentSite.CheckinMode == model.SiteCheckinModeDisabled || !currentOwner.Enabled ||
			currentSite.CheckinConfigFingerprint() != site.CheckinConfigFingerprint() || currentSite.CheckinWorkflowFingerprint(&currentOwner) != w.Fingerprint ||
			currentOwner.CredentialVersion != owner.CredentialVersion || (scheduled && (!currentOwner.AutoCheckin || !checkinTimeWithinWindow(&currentSite, time.Now()))) {
			return errors.New("签到配置已更改或不在签到窗口")
		}
		currentCredentials := &currentOwner
		if owner.ID != credentials.ID {
			currentCredentials = &model.SiteAccount{}
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(currentCredentials, credentials.ID).Error; err != nil {
				return err
			}
		}
		if currentCredentials.CredentialVersion != credentials.CredentialVersion || currentCredentials.AccessToken != credentials.AccessToken ||
			firstManagedPlatformUserID(currentCredentials) != w.AnyRouter.UserID {
			return errors.New("AnyRouter 签到凭据已更改")
		}
		if stopped := statusCheckinStopResult(&currentSite, &currentOwner, w, time.Now()); stopped != nil {
			return errors.New(stopped.Message)
		}
		w.BeforeUnchecked, w.AnyRouter.CredentialVersion = true, credentials.CredentialVersion
		reservation := *w
		return reserveStatusCheckin(tx, owner, &reservation)
	})
}
