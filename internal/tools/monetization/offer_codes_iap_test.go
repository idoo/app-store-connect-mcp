package monetization

import (
	"net/http"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/idoo/app-store-connect-mcp/internal/tool"
	"github.com/idoo/app-store-connect-mcp/internal/tool/tooltest"
)

const (
	iapBatchesPath = "/v1/inAppPurchaseOfferCodes/{id}/oneTimeUseCodes"
	iapBatchPath   = "/v1/inAppPurchaseOfferCodeOneTimeUseCodes"
	iapValuesPath  = iapBatchPath + "/{id}/values"
	iapBatchArgs   = `{"offer_code_id":"gift1","type":"one_time","number_of_codes":500,"expiration_date":"2026-07-01","confirm":true}`
)

func iapBatchKit(t *testing.T, rows string) *tooltest.Kit {
	t.Helper()
	k := newKit(t)
	k.ASC.Handle(http.MethodGet, offerOneTimeListPath, http.StatusNotFound, "")
	k.ASC.Handle(http.MethodGet, iapBatchesPath, http.StatusOK, jsonapiDoc(rows))
	k.Elicit(true)
	return k
}

func TestIAPOneTimeCodeDelivery(t *testing.T) {
	for _, redownload := range []bool{false, true} {
		name := "generate"
		if redownload {
			name = "redownload"
		}
		t.Run(name, func(t *testing.T) {
			k := iapBatchKit(t, `[]`)
			args := iapBatchArgs
			if redownload {
				args = `{"batch_id":"batch1"}`
				k.ASC.Handle(http.MethodGet, iapBatchPath+"/{id}", 200, jsonapiDoc(`{"type":"inAppPurchaseOfferCodeOneTimeUseCodes","id":"batch1"}`))
			} else {
				k.ASC.Handle(http.MethodPost, iapBatchPath, 201, `{"data":{"type":"inAppPurchaseOfferCodeOneTimeUseCodes","id":"batch1"}}`)
			}
			k.ASC.Handle(http.MethodGet, iapValuesPath, 200, "Code\nEXAMPLESECRET\n")
			res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, args))
			if strings.Contains(tooltest.JSON(t, res), "EXAMPLESECRET") {
				t.Fatal("result exposed redeemable values")
			}
			if got := k.ASC.RequestsTo(http.MethodGet, iapValuesPath); len(got) != 1 || got[0].Accept != "text/csv" || got[0].Path != iapBatchPath+"/batch1/values" {
				t.Fatalf("CSV request = %+v", got)
			}
			out := tooltest.Decode[offerCodesResultOut](t, res)
			if out.Count != 1 || out.ID != "batch1" {
				t.Fatalf("batch = %+v", out)
			}
			if b, err := k.Files.ReadFile("offer-codes/batch1.csv"); err != nil || string(b) != "code\nEXAMPLESECRET\n" {
				t.Fatalf("CSV incorrect: err=%v", err)
			}
			if info, err := os.Stat(out.File); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatalf("insecure or missing file: %v, %v", info, err)
			}
			mut := k.ASC.Mutations()
			if redownload {
				if len(mut) != 0 {
					t.Fatalf("redownload minted %d batches", len(mut))
				}
				return
			}
			if len(mut) != 1 || reqRel(t, mut[0], "offerCode") != "inAppPurchaseOfferCodes/gift1" || bodyOf(t, mut[0])["data"].(map[string]any)["type"] != "inAppPurchaseOfferCodeOneTimeUseCodes" {
				t.Fatalf("wrong mint: %+v", mut)
			}
			if a := reqAttrs(t, mut[0]); !reflect.DeepEqual(a, map[string]any{"numberOfCodes": float64(500), "expirationDate": "2026-07-01", "environment": "PRODUCTION"}) {
				t.Fatalf("wrong mint terms: %v", a)
			}
		})
	}
}

func TestIAPCustomByProductAndCampaign(t *testing.T) {
	k := newKit(t)
	k.ASC.Handle(http.MethodGet, offerGroupsPath, 200, jsonapiDoc(`[]`))
	k.ASC.Handle(http.MethodGet, "/v1/apps/{id}/inAppPurchasesV2", 200, jsonapiDoc(`[{"type":"inAppPurchases","id":"iap1","attributes":{"productId":"example.forever"}}]`))
	k.ASC.Handle(http.MethodGet, "/v2/inAppPurchases/{id}/offerCodes", 200, jsonapiDoc(`[{"type":"inAppPurchaseOfferCodes","id":"other","attributes":{"name":"Different"}},{"type":"inAppPurchaseOfferCodes","id":"gift1","attributes":{"name":"Lifetime gift"}}]`))
	const customPath = "/v1/inAppPurchaseOfferCodes/{id}/customCodes"
	const result = `{"type":"inAppPurchaseOfferCodeCustomCodes","id":"custom1","attributes":{"customCode":"GIFTS","numberOfCodes":500,"active":true}}`
	created := false
	k.ASC.HandleFunc(http.MethodGet, customPath, func(tool.Request) tooltest.Fixture {
		rows := `[]`
		if created {
			rows = "[" + result + "]"
		}
		return tooltest.Fixture{Body: []byte(jsonapiDoc(rows))}
	})
	k.ASC.HandleFunc(http.MethodPost, "/v1/inAppPurchaseOfferCodeCustomCodes", func(tool.Request) tooltest.Fixture {
		created = true
		return tooltest.Fixture{Status: http.StatusCreated, Body: []byte(jsonapiDoc(result))}
	})
	k.Elicit(true)
	const args = `{"product_id":"example.forever","campaign":"Lifetime gift","type":"custom","custom_code":"GIFTS","number_of_codes":500,"confirm":true}`
	for i := range 2 {
		res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, args))
		if i == 1 && tooltest.Decode[map[string]any](t, res)["already"] != true {
			t.Fatal("did not reuse the existing custom code")
		}
	}
	mut := k.ASC.Mutations()
	if len(mut) != 1 || reqRel(t, mut[0], "offerCode") != "inAppPurchaseOfferCodes/gift1" || !reflect.DeepEqual(reqAttrs(t, mut[0]), map[string]any{"customCode": "GIFTS", "numberOfCodes": float64(500)}) {
		t.Fatalf("wrong custom mint: %+v", mut)
	}
	tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, strings.Replace(args, ":500,", ":1000,", 1)), "invalid_arguments")
	if len(k.ASC.Mutations()) != 1 {
		t.Fatal("a conflicting custom code minted another batch")
	}
}

func TestIAPRecentBatchAndApprovalHint(t *testing.T) {
	t.Run("recent", func(t *testing.T) {
		k := iapBatchKit(t, `[{"type":"inAppPurchaseOfferCodeOneTimeUseCodes","id":"old","attributes":{"numberOfCodes":500,"expirationDate":"2026-07-01","environment":"PRODUCTION","createdDate":"2026-01-02T03:00:00Z"}}]`)
		res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, iapBatchArgs))
		if got := tooltest.Decode[map[string]any](t, res); got["already"] != true || len(res.Next) != 1 || res.Next[0].Args["batch_id"] != "old" || len(k.ASC.Mutations()) != 0 {
			t.Fatalf("repeat = %+v", res)
		}
	})
	t.Run("not approved", func(t *testing.T) {
		k := iapBatchKit(t, `[]`)
		k.ASC.Handle(http.MethodPost, iapBatchPath, 409, `{"errors":[{"status":"409","code":"STATE_ERROR.NON_APPROVED_IAP"}]}`)
		res := tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, iapBatchArgs)
		tooltest.MustFail(t, res, "api_error")
		b := tooltest.Decode[tool.ErrorBody](t, res)
		if b.Code != "STATE_ERROR.NON_APPROVED_IAP" || !strings.Contains(b.Hint, "APPROVED") || !strings.Contains(b.Hint, "Ready for Distribution") || !strings.Contains(b.Hint, "SANDBOX") {
			t.Fatalf("missing actionable hint: %+v", b)
		}
	})
}

func TestIAPBatchValidation(t *testing.T) {
	for _, args := range []string{
		strings.Replace(iapBatchArgs, ":500,", ":499,", 1),
		strings.Replace(iapBatchArgs, ":500,", ":25001,", 1),
		strings.Replace(iapBatchArgs, ":500,", `:9,"environment":"SANDBOX",`, 1),
		strings.Replace(iapBatchArgs, "2026-07-01", "2026-07-02", 1),
	} {
		k := newKit(t)
		tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, args), "invalid_arguments")
		if len(k.ASC.Requests()) != 0 {
			t.Fatal("invalid batch reached Apple")
		}
	}
}

func TestIAPSandboxBatchBeforeApproval(t *testing.T) {
	k := iapBatchKit(t, `[]`)
	k.ASC.Handle(http.MethodPost, iapBatchPath, 201, jsonapiDoc(`{"type":"inAppPurchaseOfferCodeOneTimeUseCodes","id":"sandbox1"}`))
	k.ASC.Handle(http.MethodGet, iapValuesPath, 404, "")
	args := strings.Replace(iapBatchArgs, `"number_of_codes":500`, `"number_of_codes":10,"environment":"SANDBOX"`, 1)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, args))
	if got := tooltest.Decode[offerCodesResultOut](t, res); !got.ValuesPending || got.ID != "sandbox1" || len(res.Next) != 1 || res.Next[0].Args["batch_id"] != got.ID {
		t.Fatalf("pending sandbox batch: %+v", res)
	}
	mut := k.ASC.Mutations()
	if len(mut) != 1 || reqAttrs(t, mut[0])["environment"] != "SANDBOX" || reqAttrs(t, mut[0])["numberOfCodes"] != float64(10) {
		t.Fatalf("wrong sandbox terms: %+v", mut)
	}
}
