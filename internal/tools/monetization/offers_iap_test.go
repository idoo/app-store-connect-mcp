package monetization

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/idoo/app-store-connect-mcp/internal/tool/tooltest"
)

const (
	iapCampaignPath   = "/v2/inAppPurchases/{id}/offerCodes"
	iapCampaignPrices = "/v1/inAppPurchaseOfferCodes/{id}/prices"
	iapCampaignArgs   = `{"product_id":"example.forever","kind":"offer_code","name":"Lifetime gift"`
)

func iapCampaignKit(t *testing.T, territories ...string) *tooltest.Kit {
	t.Helper()
	k := newKit(t)
	k.ASC.Handle(http.MethodGet, offerGroupsPath, 200, jsonapiDoc(`[]`))
	k.ASC.Handle(http.MethodGet, "/v1/apps/{id}/inAppPurchasesV2", 200, jsonapiDoc(`[{
		"type":"inAppPurchases","id":"iap1","attributes":{"productId":"example.forever","inAppPurchaseType":"NON_CONSUMABLE"}}]`))
	k.ASC.Handle(http.MethodGet, "/v2/inAppPurchases/{id}/inAppPurchaseAvailability", 200, `{"data":{"type":"inAppPurchaseAvailabilities","id":"av1","attributes":{"availableInNewTerritories":true}}}`)
	rows := make([]string, len(territories))
	for i, t := range territories {
		rows[i] = fmt.Sprintf(`{"type":"territories","id":%q}`, t)
	}
	k.ASC.Handle(http.MethodGet, "/v1/inAppPurchaseAvailabilities/{id}/availableTerritories", 200, jsonapiDoc("["+strings.Join(rows, ",")+"]"))
	k.ASC.Handle(http.MethodPost, "/v1/inAppPurchaseOfferCodes", 201, `{"data":{"type":"inAppPurchaseOfferCodes","id":"offer1"}}`)
	return k
}

func TestIAPOfferFreeCreateAndHumanPrompt(t *testing.T) {
	var terr []string
	for i := range 175 {
		terr = append(terr, fmt.Sprintf("A%c%c", 'A'+i/26, 'A'+i%26))
	}
	k := iapCampaignKit(t, terr...)
	k.ASC.Handle(http.MethodGet, iapCampaignPath, 200, jsonapiDoc(`[]`))
	args := iapCampaignArgs + `,"free":true`
	tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, args+`}`))
	tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, args+`,"confirm":true}`), "human_approval_required")
	if len(k.ASC.Mutations()) != 0 {
		t.Fatal("preview or unapproved call wrote to Apple")
	}
	prompts := k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, args+`,"confirm":true}`))
	if len(*prompts) != 1 || len((*prompts)[0]) >= 6000 || !strings.Contains((*prompts)[0], "free in 175 territories: "+strings.Join(terr, ", ")) {
		t.Fatalf("incomplete/oversized approval: %v", *prompts)
	}
	if got := tooltest.Decode[iapOfferResult](t, res); got.ID != "offer1" || !got.Free || got.Territories != 175 || got.ProductID != "example.forever" || string(got.Name) != "Lifetime gift" || len(res.Next) != 1 || res.Next[0].Args["offer_code_id"] != "offer1" {
		t.Fatalf("result = %+v, next = %v", got, res.Next)
	}
	mut := k.ASC.Mutations()
	if len(mut) != 1 || mut[0].Path != "/v1/inAppPurchaseOfferCodes" || reqRel(t, mut[0], "inAppPurchase") != "inAppPurchases/iap1" {
		t.Fatalf("mutation = %v", mut)
	}
	if a := reqAttrs(t, mut[0]); len(a) != 2 || a["name"] != "Lifetime gift" || !reflect.DeepEqual(a["customerEligibilities"], []any{"NON_SPENDER", "ACTIVE_SPENDER", "CHURNED_SPENDER"}) {
		t.Fatalf("attributes = %v", a)
	}
	body := bodyOf(t, mut[0])
	data := body["data"].(map[string]any)
	links := data["relationships"].(map[string]any)["prices"].(map[string]any)["data"].([]any)
	included := body["included"].([]any)
	if data["type"] != "inAppPurchaseOfferCodes" || len(links) != len(terr) || len(included) != len(terr) {
		t.Fatalf("wrong IAP campaign shape: %v", body)
	}
	seen := map[string]bool{}
	for i, v := range included {
		row := v.(map[string]any)
		id := row["id"].(string)
		if seen[id] || !strings.HasPrefix(id, "${") || !strings.HasSuffix(id, "}") || row["type"] != "inAppPurchaseOfferPrices" || !reflect.DeepEqual(links[i], map[string]any{"type": row["type"], "id": id}) {
			t.Fatalf("bad linkage: %v %v", links[i], row)
		}
		seen[id] = true
		if want := map[string]any{"territory": offerOne("territories", terr[i])}; !reflect.DeepEqual(row["relationships"], want) {
			t.Fatalf("free price has wrong relationships: %v", row)
		}
	}
}

func setIAPCampaign(k *tooltest.Kit, elig, prices string) {
	k.ASC.Handle(http.MethodGet, iapCampaignPath, 200, jsonapiDoc(`[{"type":"inAppPurchaseOfferCodes","id":"existing","attributes":{"name":"Lifetime gift","customerEligibilities":`+elig+`,"active":true}}]`))
	k.ASC.Handle(http.MethodGet, iapCampaignPrices, 200, jsonapiDoc("["+prices+"]"))
}

func iapOfferPriceFixture(t, p string) string {
	point := "null"
	if p != "" {
		point = fmt.Sprintf(`{"type":"inAppPurchasePricePoints","id":%q}`, p)
	}
	return fmt.Sprintf(`{"type":"inAppPurchaseOfferPrices","id":%q,"relationships":{"territory":{"data":{"type":"territories","id":%q}},"pricePoint":{"data":%s}}}`, "op"+t, t, point)
}

func TestIAPOfferRepeatAndExactList(t *testing.T) {
	k := iapCampaignKit(t, "USA", "SWE")
	setIAPCampaign(k, `["CHURNED_SPENDER","NON_SPENDER","ACTIVE_SPENDER"]`, iapOfferPriceFixture("SWE", "")+","+iapOfferPriceFixture("USA", ""))
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, iapCampaignArgs+`,"free":true}`))
	if d := tooltest.Decode[map[string]any](t, res); d["already"] != true || d["id"] != "existing" || res.Next[0].Args["offer_code_id"] != "existing" || len(k.ASC.Mutations()) != 0 {
		t.Fatalf("repeat = %v", d)
	}
	list := tooltest.Decode[offersListOut](t, tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_list"), k.Env, `{"product_id":"example.forever"}`)))
	if o := list.IAP.Offers[0]; o.Free == nil || !*o.Free || o.Territories != 2 || o.AtLeast {
		t.Fatalf("listed = %+v", o)
	}
}

func TestIAPOfferCannotReuseDifferentTerms(t *testing.T) {
	for _, tc := range []struct{ name, elig, prices, why string }{
		{"eligibility", `["NON_SPENDER"]`, iapOfferPriceFixture("USA", ""), "customerEligibilities"},
		{"paid", `["NON_SPENDER","ACTIVE_SPENDER","CHURNED_SPENDER"]`, iapOfferPriceFixture("USA", "point1"), "USA is paid"},
		{"territory", `["NON_SPENDER","ACTIVE_SPENDER","CHURNED_SPENDER"]`, iapOfferPriceFixture("SWE", ""), "no price in USA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := iapCampaignKit(t, "USA")
			setIAPCampaign(k, tc.elig, tc.prices)
			body := tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, iapCampaignArgs+`,"free":true,"confirm":true}`), "invalid_arguments")
			if !strings.Contains(body.Message, tc.why) || !strings.Contains(body.Message, "existing") || len(k.ASC.Mutations()) != 0 {
				t.Fatalf("ambiguous clash: %v", body.Message)
			}
		})
	}
}

func TestIAPOfferPaidEqualization(t *testing.T) {
	k := iapCampaignKit(t)
	k.ASC.Handle(http.MethodGet, iapCampaignPath, 200, jsonapiDoc(`[]`))
	k.ASC.Handle(http.MethodGet, "/v2/inAppPurchases/{id}/pricePoints", 200, jsonapiDoc(`[{"type":"inAppPurchasePricePoints","id":"pointUSA","attributes":{"customerPrice":"1.99"}}]`))
	k.ASC.Handle(http.MethodGet, "/v1/inAppPurchasePricePoints/{id}/equalizations", 200, jsonapiDoc(`[{"type":"inAppPurchasePricePoints","id":"pointSWE","attributes":{"customerPrice":"25.00"},"relationships":{"territory":{"data":{"type":"territories","id":"SWE"}}}}]`))
	prompts := k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, iapCampaignArgs+`,"prices":[{"territory":"USA","price":"1.99"}],"equalize":true,"customer_eligibilities":["NON_SPENDER"],"confirm":true}`))
	if out := tooltest.Decode[iapOfferResult](t, res); out.Free || out.Territories != 2 || len(out.Customers) != 1 {
		t.Fatalf("result = %+v", out)
	}
	included := bodyOf(t, k.ASC.Mutations()[0])["included"].([]any)
	for i, tID := range []string{"SWE", "USA"} {
		r := included[i].(map[string]any)["relationships"]
		if !reflect.DeepEqual(r, map[string]any{"territory": offerOne("territories", tID), "pricePoint": offerOne("inAppPurchasePricePoints", "point"+tID)}) || !strings.Contains((*prompts)[0], "point"+tID) {
			t.Fatalf("price = %v, prompt = %v", r, *prompts)
		}
	}
}

func TestOfferCodeRequiresProductSpecificTerms(t *testing.T) {
	k := offerKit(t)
	msg := tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, `{"kind":"offer_code","product_id":"`+offerTestProduct+`","name":"Gift","free":true}`), "invalid_arguments").Message
	if !strings.Contains(msg, "mode and duration") {
		t.Fatal(msg)
	}
	for _, extra := range []string{`,"free":true,"customer_eligibilities":["NEW"]`, `,"free":true,"auto_renew":false`, `,"free":true,"prices":[{"territory":"USA","price":"1.99"}]`, `,"free":true,"equalize":true`, `,"prices":[{"territory":"USA"}]`} {
		k := iapCampaignKit(t, "USA")
		tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, iapCampaignArgs+extra+`}`), "invalid_arguments")
		if len(k.ASC.Mutations()) != 0 {
			t.Fatal("invalid arguments wrote to Apple")
		}
	}
}
