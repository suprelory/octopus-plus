package sitesync

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/suprelory/octopus-plus/internal/db"
	"github.com/suprelory/octopus-plus/internal/model"
	"github.com/suprelory/octopus-plus/internal/op"
)

func anyRouterFixture(t *testing.T, ctx context.Context, url string, linked bool) (*model.Site, *model.SiteAccount, *model.SiteAccount) {
	t.Helper()
	var site, sourceSite *model.Site
	var owner, credentials *model.SiteAccount
	id := 24680
	if linked {
		sourceSite = &model.Site{Name: "Router subscription", Platform: model.SitePlatformAnyRouter, BaseURL: url, Enabled: true}
		if err := op.SiteCreate(sourceSite, ctx); err != nil {
			t.Fatal(err)
		}
	}
	site = &model.Site{Name: "Router checkin", Kind: model.SiteKindCheckin, Platform: model.SitePlatformAnyRouter, BaseURL: url, CheckinTimezone: "UTC", Enabled: true}
	if linked {
		site.LinkedSiteID = &sourceSite.ID
	}
	if err := op.SiteCreate(site, ctx); err != nil {
		t.Fatal(err)
	}
	credentials = &model.SiteAccount{Name: "Router member", SiteID: site.ID, CredentialType: model.SiteCredentialTypeAccessToken, AccessToken: "Bearer test-access-token", PlatformUserID: &id, Enabled: true}
	if linked {
		credentials.SiteID = sourceSite.ID
	}
	if err := op.SiteAccountCreate(credentials, ctx); err != nil {
		t.Fatal(err)
	}
	owner = credentials
	if linked {
		owner = &model.SiteAccount{Name: "Linked checkin", SiteID: site.ID, CredentialType: model.SiteCredentialTypeLinkedAccount, LinkedAccountID: &credentials.ID, Enabled: true}
		if err := op.SiteAccountCreate(owner, ctx); err != nil {
			t.Fatal(err)
		}
	}
	return site, owner, credentials
}

func TestAnyRouterMonthlyCheckin(t *testing.T) {
	day := time.Now().UTC().Format(time.DateOnly)
	for _, tc := range []struct {
		name, receipt, records, rate, reason, reward string
		already, linked                              bool
	}{
		{"dated record wins", `{"success":true,"data":{"checkin_date":"DAY","quota_awarded":7}}`, `{"checkin_date":"DAY","quota_awarded":1250000}`, "1000000", model.SiteCheckinReasonCheckedIn, "1.25", false, true},
		{"zero overrides receipt", `{"success":true,"data":{"checkin_date":"DAY","quota_awarded":7}}`, `{"checkin_date":"DAY","quota_awarded":0}`, "1", model.SiteCheckinReasonCheckedIn, "0", false, false},
		{"use receipt and default rate", `{"success":true,"data":{"checkin_date":"DAY","quota_awarded":42}}`, `{"checkin_date":"DAY"}`, "0", model.SiteCheckinReasonCheckedIn, "0.000084", false, false},
		{"exact integer", `{"success":true,"data":{"checkin_date":"DAY","quota_awarded":0}}`, `{"checkin_date":"DAY","quota_awarded":9223372036854775807}`, "2.5", model.SiteCheckinReasonCheckedIn, "3689348814741910322.8", false, false},
		{"already signed", "", `{"checkin_date":"DAY","quota_awarded":42}`, "500000", model.SiteCheckinReasonAlreadyCheckedIn, "0.000084", true, false},
		{"duplicate key", `{"success":false,"message_key":"already checked in today","message":"已签"}`, `{"checkin_date":"DAY","quota_awarded":42}`, "500000", model.SiteCheckinReasonAlreadyCheckedIn, "0.000084", false, false},
		{"wrong day", `{"success":true,"data":{"checkin_date":"1999-01-01","quota_awarded":100}}`, `{"checkin_date":"DAY","quota_awarded":1}`, "1000000000", model.SiteCheckinReasonConfirmed, "0.000000001", false, false},
		{"generic receipt", `{"success":true,"message":"ok"}`, `{"checkin_date":"DAY"}`, "500000", model.SiteCheckinReasonConfirmed, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupProjectTestDB(t)
			var posts, profiles, rates atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/prefix/api/status" {
					rates.Add(1)
					if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" || r.Header.Get("New-Api-User") != "" {
						t.Error("public metadata used account credentials")
					}
					fmt.Fprintf(w, `{"success":true,"data":{"quota_per_unit":%s}}`, tc.rate)
					return
				}
				if r.Header.Get("Authorization") != "Bearer test-access-token" || r.Header.Get("New-Api-User") != "24680" {
					t.Error("incorrect account headers")
				}
				if _, err := r.Cookie("session"); err == nil {
					t.Error("unexpected session authentication")
				}
				switch r.URL.Path {
				case "/prefix/api/user/self":
					profiles.Add(1)
					w.Header().Add("Set-Cookie", "session=ignored; Path=/")
					fmt.Fprint(w, `{"success":true,"data":{"id":24680,"quota":2500000,"used_quota":10}}`)
				case "/prefix/api/user/checkin":
					if r.Method == http.MethodPost {
						posts.Add(1)
						body, _ := io.ReadAll(r.Body)
						if len(body) != 0 || r.URL.RawQuery != "" {
							t.Error("expected empty POST")
						}
						fmt.Fprint(w, strings.ReplaceAll(tc.receipt, "DAY", day))
					} else {
						if r.Method != http.MethodGet || r.URL.Query().Get("month") != day[:7] {
							t.Error("incorrect status request")
						}
						if tc.already || posts.Load() != 0 {
							fmt.Fprintf(w, `{"success":true,"data":{"stats":{"checked_in_today":true,"records":[%s]}}}`, strings.ReplaceAll(tc.records, "DAY", day))
						} else {
							fmt.Fprint(w, `{"success":true,"data":{"stats":{"checked_in_today":false,"records":[]}}}`)
						}
					}
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer server.Close()
			_, owner, credentials := anyRouterFixture(t, ctx, server.URL+"/prefix", tc.linked)
			result, err := CheckinAccount(ctx, owner.ID)
			if err != nil || result == nil || result.Status != model.SiteExecutionStatusSuccess || result.Reason != tc.reason || result.Reward != tc.reward {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if (tc.already && posts.Load() != 0) || (!tc.already && posts.Load() != 1) || profiles.Load() != 2 || rates.Load() != 1 {
				t.Fatalf("posts=%d profiles=%d rates=%d", posts.Load(), profiles.Load(), rates.Load())
			}
			replayed, err := CheckinAccount(ctx, owner.ID)
			if err != nil || !replayed.Replayed || replayed.LogID != result.LogID || replayed.Reward != "" || profiles.Load() != 2 {
				t.Fatalf("replay=%+v err=%v", replayed, err)
			}
			if tc.linked {
				source, _ := op.SiteAccountGet(credentials.ID, ctx)
				account, _ := op.SiteAccountGet(owner.ID, ctx)
				if source.Balance != 2.5 || account.Balance != source.Balance || source.CheckinPending != nil || account.AccessToken != "" {
					t.Fatal("incorrect linked balance or workflow owner")
				}
			}
			if tc.reason != model.SiteCheckinReasonCheckedIn {
				stats, err := op.SiteCheckinStats(ctx, op.SiteCheckinLogFilter{AccountID: owner.ID})
				if err != nil || stats.TotalReward != 0 {
					t.Fatalf("non-new reward credited: %+v, %v", stats, err)
				}
			}
		})
	}
}

func TestAnyRouterUncertainSubmissionResumesOriginalMonth(t *testing.T) {
	ctx := setupProjectTestDB(t)
	var posts, reads atomic.Int32
	var recovered atomic.Bool
	target := time.Now().UTC().AddDate(0, -2, 0).Format(time.DateOnly)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/self":
			fmt.Fprint(w, `{"success":true,"data":{"id":24680}}`)
		case anyRouterCheckinPath:
			if r.Method == http.MethodPost {
				posts.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			reads.Add(1)
			if recovered.Load() {
				if r.URL.Query().Get("month") != target[:7] {
					t.Error("did not use original month")
				}
				fmt.Fprintf(w, `{"success":true,"data":{"stats":{"checked_in_today":false,"records":[{"checkin_date":%q}]}}}`, target)
			} else {
				fmt.Fprint(w, `{"success":true,"data":{"stats":{"checked_in_today":false,"records":[]}}}`)
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer server.Close()
	_, owner, _ := anyRouterFixture(t, ctx, server.URL, true)
	first, err := CheckinAccount(ctx, owner.ID)
	if err != nil || first.Status != model.SiteExecutionStatusPending || !first.Workflow.Submitted {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	first.Workflow.Date = target
	if err := db.GetDB().Model(owner).Select("checkin_pending").Updates(&model.SiteAccount{CheckinPending: first.Workflow}).Error; err != nil {
		t.Fatal(err)
	}
	recovered.Store(true)
	second, err := CheckinAccount(ctx, owner.ID)
	if err != nil || second.Reason != model.SiteCheckinReasonConfirmed || second.LogID != first.LogID || posts.Load() != 1 || reads.Load() != 3 {
		t.Fatalf("second=%+v err=%v posts=%d reads=%d", second, err, posts.Load(), reads.Load())
	}
}

func TestAnyRouterReceiptAfterCredentialRotation(t *testing.T) {
	for _, rotate := range []bool{false, true} {
		t.Run(fmt.Sprint(rotate), func(t *testing.T) {
			ctx := setupProjectTestDB(t)
			day := time.Now().UTC().Format(time.DateOnly)
			var posts, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/user/self":
					fmt.Fprint(w, `{"success":true,"data":{"id":24680}}`)
				case "/api/status":
					fmt.Fprint(w, `{"success":true,"data":{"quota_per_unit":1000000000}}`)
				case anyRouterCheckinPath:
					if r.Method == http.MethodPost {
						posts.Add(1)
						fmt.Fprintf(w, `{"success":true,"data":{"checkin_date":%q,"quota_awarded":1}}`, day)
						return
					}
					switch reads.Add(1) {
					case 1:
						fmt.Fprint(w, `{"success":true,"data":{"stats":{"checked_in_today":false,"records":[]}}}`)
					case 2:
						w.WriteHeader(http.StatusServiceUnavailable)
					default:
						fmt.Fprintf(w, `{"success":true,"data":{"stats":{"checked_in_today":true,"records":[{"checkin_date":%q}]}}}`, day)
					}
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer server.Close()
			_, owner, source := anyRouterFixture(t, ctx, server.URL, true)
			first, err := CheckinAccount(ctx, owner.ID)
			if err != nil || first.Status != model.SiteExecutionStatusPending || first.Reward != "" {
				t.Fatalf("first=%+v err=%v", first, err)
			}
			if rotate {
				token := "replacement-token"
				if _, err := op.SiteAccountUpdate(&model.SiteAccountUpdateRequest{ID: source.ID, AccessToken: &token}, ctx); err != nil {
					t.Fatal(err)
				}
			}
			result, err := CheckinAccount(ctx, owner.ID)
			if err != nil || result.Status != model.SiteExecutionStatusSuccess || result.LogID != first.LogID || posts.Load() != 1 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			stats, err := op.SiteCheckinStats(ctx, op.SiteCheckinLogFilter{AccountID: owner.ID})
			if err != nil {
				t.Fatal(err)
			}
			if rotate {
				if result.Reason != model.SiteCheckinReasonConfirmed || result.Reward != "" || stats.TotalReward != 0 {
					t.Fatalf("credited a stale receipt: %+v", result)
				}
			} else if result.Reason != model.SiteCheckinReasonCheckedIn || result.Reward != "0.000000001" || stats.TotalReward != 1e-9 {
				t.Fatalf("lost the saved receipt: %+v stats=%+v", result, stats)
			}
		})
	}
}

func TestAnyRouterCheckinCredentials(t *testing.T) {
	id := 42
	account := &model.SiteAccount{CredentialType: model.SiteCredentialTypeAccessToken, PlatformUserID: &id}
	for _, tc := range []struct{ raw, want string }{
		{"Bearer personal-token==", "personal-token=="}, {"bearer opaque", "opaque"},
		{"session=obsolete", ""}, {"token=old", ""}, {"session=a;token=b", ""}, {"Bearer", ""}, {"a\nb", ""},
	} {
		account.AccessToken = tc.raw
		if got, err := account.AnyRouterCheckinToken(); got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("input %q: got %q, %v", tc.raw, got, err)
		}
	}
	account.AccessToken, account.PlatformUserID = "personal-token", nil
	if _, err := account.AnyRouterCheckinToken(); err == nil {
		t.Fatal("missing user ID was accepted")
	}
	account.PlatformUserID, account.CredentialType = &id, model.SiteCredentialTypeUsernamePassword
	if _, err := account.AnyRouterCheckinToken(); err == nil {
		t.Fatal("login credentials were accepted")
	}
}

func TestAnyRouterDiscoverUsesKnownAndActualUserID(t *testing.T) {
	for _, actualID := range []int{24680, 13579} {
		t.Run(fmt.Sprint(actualID), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("New-API-User") != "24680" {
					t.Error("configured ID was not tried first")
				}
				_, _ = fmt.Fprintf(w, `{"success":true,"data":{"id":%d}}`, actualID)
			}))
			defer server.Close()
			knownID := 24680
			account := &model.SiteAccount{PlatformUserID: &knownID}
			id, err := anyRouterDiscoverUserID(context.Background(), &model.Site{BaseURL: server.URL}, account, "session=opaque")
			if err != nil || id != actualID || firstManagedPlatformUserID(account) != actualID || calls.Load() != 1 {
				t.Fatalf("id=%d err=%v requests=%d", id, err, calls.Load())
			}
		})
	}
}

func TestAnyRouterUnknownUserIDDoesNotEnumerateUnrelatedAccounts(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("New-API-User") != "" {
			t.Error("guessed an unrelated user ID")
		}
		_, _ = w.Write([]byte(`{"success":false,"message":"missing New-API-User"}`))
	}))
	defer server.Close()
	id, err := anyRouterDiscoverUserID(context.Background(), &model.Site{BaseURL: server.URL}, &model.SiteAccount{}, "session=opaque")
	if err != nil || id != 0 || calls.Load() != 1 {
		t.Fatalf("id=%d err=%v requests=%d", id, err, calls.Load())
	}
}
