package monetization

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/idoo/app-store-connect-mcp/internal/tool"
	"github.com/idoo/app-store-connect-mcp/internal/tool/tooltest"
)

const (
	offerTestProduct = "se.jvcr.hjul.plus.year"
	offerGroupsPath  = "/v1/apps/{id}/subscriptionGroups"
)

// offerKit is newKit with the app's single subscription s1 registered.
func offerKit(t *testing.T) *tooltest.Kit {
	t.Helper()
	k := newKit(t)
	k.ASC.Handle(http.MethodGet, offerGroupsPath, http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionGroups","id":"g1","attributes":{"referenceName":"Plus"},
		  "relationships":{"subscriptions":{"data":[{"type":"subscriptions","id":"s1"}]}}}]`,
		`{"type":"subscriptions","id":"s1","attributes":{"productId":"`+offerTestProduct+`","name":"Yearly"}}`))
	return k
}

// offerPricesDoc is the prices of an existing promo/win-back offer:
// territory→price point pairs ("USA:ppUSA").
func offerPricesDoc(priceType string, pairs ...string) string {
	var rows, inc []string
	for i, p := range pairs {
		terr, pp, _ := strings.Cut(p, ":")
		rows = append(rows, fmt.Sprintf(`{"type":%q,"id":"op%d","relationships":{"territory":{"data":{"type":"territories","id":%q}},`+
			`"subscriptionPricePoint":{"data":{"type":"subscriptionPricePoints","id":%q}}}}`, priceType, i, terr, pp))
		inc = append(inc, fmt.Sprintf(`{"type":"subscriptionPricePoints","id":%q,"attributes":{"customerPrice":"%d.99"}}`, pp, i))
	}
	return jsonapiDoc("["+strings.Join(rows, ",")+"]", inc...)
}

// offerMutationBodies returns "METHOD path" plus decoded body of each mutation.
func offerMutationBodies(t *testing.T, k *tooltest.Kit) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range k.ASC.Mutations() {
		out = append(out, map[string]any{"request": r.Method + " " + r.Path, "body": bodyOf(t, r)})
	}
	return out
}

func TestOffersListOneSubscription(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/introductoryOffers", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionIntroductoryOffers","id":"io1","attributes":{"offerMode":"FREE_TRIAL","duration":"ONE_WEEK","numberOfPeriods":1},
		   "relationships":{"territory":{"data":{"type":"territories","id":"USA"}},"subscriptionPricePoint":{"data":null}}},
		  {"type":"subscriptionIntroductoryOffers","id":"io2","attributes":{"offerMode":"FREE_TRIAL","duration":"ONE_WEEK","numberOfPeriods":1},
		   "relationships":{"territory":{"data":{"type":"territories","id":"GBR"}}}},
		  {"type":"subscriptionIntroductoryOffers","id":"io3","attributes":{"offerMode":"PAY_AS_YOU_GO","duration":"ONE_MONTH","numberOfPeriods":3},
		   "relationships":{"territory":{"data":{"type":"territories","id":"SWE"}},"subscriptionPricePoint":{"data":{"type":"subscriptionPricePoints","id":"ppSWE"}}}}]`,
		`{"type":"subscriptionPricePoints","id":"ppSWE","attributes":{"customerPrice":"19.0"}}`))
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/promotionalOffers", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionPromotionalOffers","id":"po1","attributes":{"name":"Winter","offerCode":"winter","offerMode":"PAY_UP_FRONT","duration":"THREE_MONTHS","numberOfPeriods":1},
		   "relationships":{"prices":{"data":[{"type":"subscriptionPromotionalOfferPrices","id":"p1"},{"type":"subscriptionPromotionalOfferPrices","id":"p2"}]}}}]`))
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/winBackOffers", http.StatusOK, jsonapiDoc(
		`[{"type":"winBackOffers","id":"wb1","attributes":{"referenceName":"Come back","offerId":"comeback","offerMode":"PAY_AS_YOU_GO","duration":"ONE_MONTH","periodCount":2,
		   "customerEligibilityPaidSubscriptionDurationInMonths":3,"customerEligibilityTimeSinceLastSubscribedInMonths":{"minimum":1,"maximum":6},"priority":"HIGH","startDate":"2026-11-01"},
		   "relationships":{"prices":{"data":[{"type":"winBackOfferPrices","id":"w1"}]}}}]`))
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/offerCodes", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionOfferCodes","id":"oc1","attributes":{"name":"Spring","customerEligibilities":["NEW"],"offerEligibility":"STACK_WITH_INTRO_OFFERS",
		   "offerMode":"FREE_TRIAL","duration":"ONE_MONTH","numberOfPeriods":1,"totalNumberOfCodes":110,"productionCodeCount":100,"sandboxCodeCount":10,"active":true},
		   "relationships":{"oneTimeUseCodes":{"data":[{"type":"subscriptionOfferCodeOneTimeUseCodes","id":"ot1"}]},
		    "customCodes":{"data":[{"type":"subscriptionOfferCodeCustomCodes","id":"cc1"}]},"prices":{"data":[]}}}]`,
		`{"type":"subscriptionOfferCodeCustomCodes","id":"cc1","attributes":{"customCode":"HJULSPRING","numberOfCodes":10,"active":true}}`))

	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_list"), k.Env, `{"product_id":"`+offerTestProduct+`"}`))
	equalLines(t, requestLog(k.ASC.Requests()), []string{
		"GET /v1/apps/app1/subscriptionGroups",
		"GET /v1/subscriptions/s1/introductoryOffers",
		"GET /v1/subscriptions/s1/promotionalOffers",
		"GET /v1/subscriptions/s1/winBackOffers",
		"GET /v1/subscriptions/s1/offerCodes",
	})
	tooltest.AssertGolden(t, "testdata/offers/offers_list.json", res)
	out := tooltest.Decode[offersListOut](t, res)
	s := out.Subscriptions[0]
	if s.Counts[offerKindIntro] != 3 || s.Counts[offerKindPromo] != 1 || s.Counts[offerKindWinBack] != 1 || s.Counts[offerKindCode] != 1 {
		t.Fatalf("counts = %v", s.Counts)
	}
	trial := s.Offers[0]
	if trial.Territories != 2 || len(trial.IDs) != 2 || trial.Mode != "FREE_TRIAL" {
		t.Fatalf("grouped trial = %+v", trial)
	}
	code := s.Offers[len(s.Offers)-1]
	if code.Codes == nil || code.Codes.Total != 110 || code.Codes.OneTimeBatches != 1 || len(code.Codes.CustomCodes) != 1 {
		t.Fatalf("offer code = %+v", code)
	}
}

func TestOffersCreateIntroPerTerritory(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/pricePoints", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionPricePoints","id":"ppUSA049","attributes":{"customerPrice":"0.49"}},
		  {"type":"subscriptionPricePoints","id":"ppUSA099","attributes":{"customerPrice":"0.99"}}]`))
	// GBR already has an intro offer: it is skipped, never re-created.
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/introductoryOffers", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionIntroductoryOffers","id":"io1","attributes":{"offerMode":"PAY_AS_YOU_GO","duration":"ONE_MONTH","numberOfPeriods":3},
		   "relationships":{"territory":{"data":{"type":"territories","id":"GBR"}}}}]`))
	k.ASC.Handle(http.MethodPost, "/v1/subscriptionIntroductoryOffers", http.StatusCreated,
		`{"data":{"type":"subscriptionIntroductoryOffers","id":"ioN","attributes":{"offerMode":"PAY_AS_YOU_GO"}}}`)

	args := `{"product_id":"` + offerTestProduct + `",
		"kind":"intro","mode":"PAY_AS_YOU_GO","duration":"ONE_MONTH","periods":3,"start_date":"2026-11-01",
		"prices":[{"territory":"usa","price":"0.99"},{"territory":"GBR","price_point_id":"ppGBR"}]`
	// Preview: terms and territory prices, nothing created.
	prev := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, args+`}`))
	if pv := tooltest.JSON(t, prev.Data); !strings.Contains(pv, `"needs_confirm"`) || !strings.Contains(pv, `"USA":"0.99"`) ||
		!strings.Contains(pv, "PAY_AS_YOU_GO") || len(k.ASC.Mutations()) != 0 {
		t.Fatalf("preview = %s", pv)
	}
	// RequireHuman: the agent's confirm alone is refused.
	tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, args+`,"confirm":true}`), "human_approval_required")
	k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, args+`,"confirm":true}`))
	// One lookup each: preview, refused confirm, approval ask, approved re-run.
	if got := k.ASC.RequestsTo(http.MethodGet, "/v1/subscriptions/{id}/pricePoints"); len(got) != 4 || got[0].Query.Get("filter[territory]") != "USA" {
		t.Fatalf("price point lookup = %+v", got)
	}
	tooltest.AssertGolden(t, "testdata/offers/intro_create_requests.json", offerMutationBodies(t, k))
	out := tooltest.Decode[offersCreateOut](t, res)
	if out.Created != 1 || len(out.Skipped) != 1 || out.Skipped[0] != "GBR" || out.Territories != 2 {
		t.Fatalf("out = %+v", out)
	}
}

func TestOffersCreatePromoRepeatIsAlready(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/promotionalOffers", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionPromotionalOffers","id":"po1","attributes":{"name":"Winter","offerCode":"winter","offerMode":"PAY_UP_FRONT","duration":"THREE_MONTHS","numberOfPeriods":1},
		   "relationships":{"prices":{"data":[{"type":"subscriptionPromotionalOfferPrices","id":"p1"}]}}}]`))
	k.ASC.Handle(http.MethodGet, "/v1/subscriptionPromotionalOffers/{id}/prices", http.StatusOK,
		offerPricesDoc("subscriptionPromotionalOfferPrices", "USA:ppUSA"))
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, `{"product_id":"`+offerTestProduct+`",
		"kind":"promotional","name":"Winter","identifier":"winter","mode":"PAY_UP_FRONT","duration":"THREE_MONTHS",
		"prices":[{"territory":"USA","price_point_id":"ppUSA"}]}`))
	if m := k.ASC.Mutations(); len(m) != 0 {
		t.Fatalf("repeat must not write: %+v", m)
	}
	got := tooltest.Decode[map[string]any](t, res)
	if got["already"] != true || got["offer"].(map[string]any)["id"] != "po1" {
		t.Fatalf("result = %v", got)
	}
}

// RB-2: a promo or win-back offer with equal terms but other territory
// prices is a clash naming the price differences, never "already".
func TestOffersCreatePromoOtherPricesFails(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/promotionalOffers", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionPromotionalOffers","id":"po1","attributes":{"name":"Winter","offerCode":"winter","offerMode":"PAY_UP_FRONT","duration":"THREE_MONTHS","numberOfPeriods":1}}]`))
	k.ASC.Handle(http.MethodGet, "/v1/subscriptionPromotionalOffers/{id}/prices", http.StatusOK,
		offerPricesDoc("subscriptionPromotionalOfferPrices", "USA:ppUSAold", "DEU:ppDEU"))
	body := tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, `{"product_id":"`+offerTestProduct+`",
		"kind":"promotional","name":"Winter","identifier":"winter","mode":"PAY_UP_FRONT","duration":"THREE_MONTHS",
		"prices":[{"territory":"USA","price_point_id":"ppUSA"},{"territory":"GBR","price_point_id":"ppGBR"}]}`), "invalid_arguments")
	for _, want := range []string{"po1", "USA price is 0.99, requested price point ppUSA", "no price in GBR", "also priced in DEU"} {
		if !strings.Contains(body.Message, want) {
			t.Errorf("message lacks %q: %s", want, body.Message)
		}
	}
	if len(k.ASC.Mutations()) != 0 {
		t.Fatalf("clash must not write: %+v", k.ASC.Mutations())
	}
}

// A promotional offer clashing by identifier with different terms is an
// error naming the existing offer, never "already".
func TestOffersCreatePromoClashWithOtherTermsFails(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/promotionalOffers", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionPromotionalOffers","id":"po1","attributes":{"name":"Winter","offerCode":"winter","offerMode":"FREE_TRIAL","duration":"ONE_WEEK","numberOfPeriods":1}}]`))
	k.ASC.Handle(http.MethodGet, "/v1/subscriptionPromotionalOffers/{id}/prices", http.StatusOK,
		offerPricesDoc("subscriptionPromotionalOfferPrices", "USA:ppUSA"))
	body := tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, `{"product_id":"`+offerTestProduct+`",
		"kind":"promotional","name":"Summer","identifier":"winter","mode":"PAY_UP_FRONT","duration":"ONE_YEAR",
		"prices":[{"territory":"USA","price_point_id":"ppUSA"}]}`), "invalid_arguments")
	if !strings.Contains(body.Message, "po1") || !strings.Contains(body.Message, `"Winter"`) ||
		!strings.Contains(body.Message, "offerMode is FREE_TRIAL, requested PAY_UP_FRONT") || len(k.ASC.Mutations()) != 0 {
		t.Fatalf("body = %+v", body)
	}
}

// A win-back offer with the same identifier but other eligibility is an
// error, not "already".
func TestOffersCreateWinBackClashWithOtherTermsFails(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/winBackOffers", http.StatusOK, jsonapiDoc(
		`[{"type":"winBackOffers","id":"wb1","attributes":{"referenceName":"Back","offerId":"back","offerMode":"FREE_TRIAL","duration":"ONE_WEEK",
		  "periodCount":1,"priority":"NORMAL","startDate":"2026-11-01","customerEligibilityPaidSubscriptionDurationInMonths":6,
		  "customerEligibilityTimeSinceLastSubscribedInMonths":{"minimum":1,"maximum":12}}}]`))
	k.ASC.Handle(http.MethodGet, "/v1/winBackOffers/{id}/prices", http.StatusOK, offerPricesDoc("winBackOfferPrices", "USA:ppUSA"))
	args := `{"product_id":"` + offerTestProduct + `","kind":"win_back","name":"Back","identifier":"back","mode":"FREE_TRIAL","duration":"ONE_WEEK",
		"start_date":"2026-11-01","paid_months":6,"lapsed_min_months":%d,"lapsed_max_months":12,"prices":[{"territory":"USA","price_point_id":"ppUSA"}]}`
	same := tooltest.Decode[map[string]any](t, tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, fmt.Sprintf(args, 1))))
	if same["already"] != true {
		t.Fatalf("identical win-back = %v", same)
	}
	body := tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, fmt.Sprintf(args, 3)), "invalid_arguments")
	if !strings.Contains(body.Message, "wb1") || !strings.Contains(body.Message, "customerEligibilityTimeSinceLastSubscribedInMonths") {
		t.Fatalf("body = %+v", body)
	}
}

func TestOffersCreatePromoBody(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/promotionalOffers", http.StatusOK, jsonapiDoc(`[]`))
	k.ASC.Handle(http.MethodPost, "/v1/subscriptionPromotionalOffers", http.StatusCreated,
		`{"data":{"type":"subscriptionPromotionalOffers","id":"poN","attributes":{"name":"Winter","offerCode":"winter","offerMode":"PAY_UP_FRONT"}}}`)
	k.Elicit(true)
	tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, `{"product_id":"`+offerTestProduct+`",
		"kind":"promotional","name":"Winter","identifier":"winter","mode":"PAY_UP_FRONT","duration":"THREE_MONTHS",
		"prices":[{"territory":"USA","price_point_id":"ppUSA"}],"confirm":true}`))
	body := bodyOf(t, k.ASC.Mutations()[0])
	inc, _ := body["included"].([]any)
	if len(inc) != 1 || reqRel(t, k.ASC.Mutations()[0], "subscription") != "subscriptions/s1" {
		t.Fatalf("body = %v", body)
	}
}

func TestOffersCreateWinBackEqualized(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/winBackOffers", http.StatusOK, jsonapiDoc(`[]`))
	k.ASC.Handle(http.MethodGet, "/v1/subscriptionPricePoints/{id}/equalizations", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionPricePoints","id":"ppGBR","attributes":{"customerPrice":"0.99"},"relationships":{"territory":{"data":{"type":"territories","id":"GBR"}}}},
		  {"type":"subscriptionPricePoints","id":"ppDEU","attributes":{"customerPrice":"1.09"},"relationships":{"territory":{"data":{"type":"territories","id":"DEU"}}}}]`,
		`{"type":"territories","id":"GBR","attributes":{"currency":"GBP"}}`, `{"type":"territories","id":"DEU","attributes":{"currency":"EUR"}}`))
	k.ASC.Handle(http.MethodPost, "/v1/winBackOffers", http.StatusCreated,
		`{"data":{"type":"winBackOffers","id":"wbN","attributes":{"referenceName":"Come back","offerId":"comeback","priority":"NORMAL"}}}`)

	k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, `{"product_id":"`+offerTestProduct+`",
		"kind":"win_back","name":"Come back","identifier":"comeback","mode":"PAY_AS_YOU_GO","duration":"ONE_MONTH","periods":2,
		"start_date":"2026-11-01","paid_months":3,"lapsed_min_months":1,"lapsed_max_months":6,
		"prices":[{"territory":"USA","price_point_id":"ppUSA"}],"equalize":true,"confirm":true}`))
	tooltest.AssertGolden(t, "testdata/offers/winback_create_requests.json", offerMutationBodies(t, k))
	out := tooltest.Decode[offersCreateOut](t, res)
	if out.Created != 1 || out.Territories != 3 || out.Offer == nil || out.Offer.ID != "wbN" {
		t.Fatalf("out = %+v", out)
	}
}

func TestOffersCreateOfferCodeCampaignFreeTrial(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/offerCodes", http.StatusOK, jsonapiDoc(`[]`))
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/subscriptionAvailability", http.StatusOK,
		`{"data":{"type":"subscriptionAvailabilities","id":"av1","attributes":{"availableInNewTerritories":true}}}`)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptionAvailabilities/{id}/availableTerritories", http.StatusOK, jsonapiDoc(
		`[{"type":"territories","id":"USA"},{"type":"territories","id":"SWE"},{"type":"territories","id":"GBR"}]`))
	k.ASC.Handle(http.MethodPost, "/v1/subscriptionOfferCodes", http.StatusCreated,
		`{"data":{"type":"subscriptionOfferCodes","id":"ocN","attributes":{"name":"Spring","active":true}}}`)

	k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, `{"product_id":"`+offerTestProduct+`",
		"kind":"offer_code","name":"Spring","mode":"FREE_TRIAL","duration":"ONE_MONTH",
		"customer_eligibilities":["NEW","EXPIRED"],"offer_eligibility":"STACK_WITH_INTRO_OFFERS",
		"prices":[{"territory":"USA"}],"equalize":true,"confirm":true}`))
	tooltest.AssertGolden(t, "testdata/offers/offer_code_create_requests.json", offerMutationBodies(t, k))
	if len(res.Next) != 1 || res.Next[0].Tool != "offer_codes_generate" || res.Next[0].Args["offer_code_id"] != "ocN" {
		t.Fatalf("next = %+v", res.Next)
	}
	if out := tooltest.Decode[offersCreateOut](t, res); out.Territories != 3 {
		t.Fatalf("out = %+v", out)
	}
}

func TestOffersCreateRejectsBeforeRequests(t *testing.T) {
	for name, args := range map[string]string{
		"win-back without eligibility": `{"product_id":"x","kind":"win_back","name":"a","identifier":"b","mode":"FREE_TRIAL","duration":"ONE_WEEK","start_date":"2026-11-01","prices":[{"territory":"USA"}]}`,
		"offer code without customers": `{"product_id":"x","kind":"offer_code","name":"a","offer_eligibility":"STACK_WITH_INTRO_OFFERS","mode":"FREE_TRIAL","duration":"ONE_WEEK","prices":[{"territory":"USA"}]}`,
		"promo with dates":             `{"product_id":"x","kind":"promotional","name":"a","identifier":"b","mode":"FREE_TRIAL","duration":"ONE_WEEK","start_date":"2026-11-01","prices":[{"territory":"USA"}]}`,
		"bad date":                     `{"product_id":"x","kind":"intro","mode":"FREE_TRIAL","duration":"ONE_WEEK","start_date":"11/01/2026","prices":[{"territory":"USA"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, args), "invalid_arguments")
			if n := len(k.ASC.Requests()); n != 0 {
				t.Fatalf("%d requests before validation", n)
			}
		})
	}
}

func TestOfferCodesGenerateOneTimeWithValues(t *testing.T) {
	k := newKit(t)
	// An older batch of the same shape does not block a new one.
	k.ASC.Handle(http.MethodGet, offerOneTimeListPath, http.StatusOK, jsonapiDoc(
		`[`+offerBatchDoc("ot0", 500, "2026-06-30", "2025-11-01T10:00:00Z")+`]`))
	k.ASC.Handle(http.MethodPost, "/v1/subscriptionOfferCodeOneTimeUseCodes", http.StatusCreated,
		`{"data":{"type":"subscriptionOfferCodeOneTimeUseCodes","id":"otN","attributes":{"numberOfCodes":500,"active":true}}}`)
	var csv strings.Builder
	csv.WriteString("Code\n")
	for i := range 500 {
		fmt.Fprintf(&csv, "CODE%03dX9\n", i)
	}
	k.ASC.HandleFixture(http.MethodGet, "/v1/subscriptionOfferCodeOneTimeUseCodes/{id}/values", tooltest.Fixture{Status: http.StatusOK, Body: []byte(csv.String())})

	args := `{"offer_code_id":"oc1","type":"one_time","number_of_codes":500,"expiration_date":"2026-06-30"`
	prev := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, args+`}`))
	if pv := tooltest.JSON(t, prev.Data); !strings.Contains(pv, `"needs_confirm"`) || len(k.ASC.Mutations()) != 0 {
		t.Fatalf("preview = %s", pv)
	}
	k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, args+`,"confirm":true}`))
	tooltest.AssertGolden(t, "testdata/offers/one_time_requests.json", offerMutationBodies(t, k))
	out := tooltest.Decode[offerCodesResultOut](t, res)
	if out.ID != "otN" || out.Count != 500 || out.Sensitive == "" || out.File != filepath.Join(k.Files.Root, "offer-codes", "otN.csv") {
		t.Fatalf("out = %+v", out)
	}
	// Code values go to the confined file, never to the agent.
	if js := tooltest.JSON(t, res.Data); strings.Contains(js, "CODE000X9") {
		t.Fatalf("result leaks code values: %s", js)
	}
	file, err := k.Files.ReadFile("offer-codes/otN.csv")
	if err != nil || !strings.HasPrefix(string(file), "code\nCODE000X9\n") || strings.Count(string(file), "\n") != 501 {
		t.Fatalf("codes file = %q, %v", file, err)
	}
	// Redeemable codes never get committed: the directory ignores itself.
	if ig, err := k.Files.ReadFile("offer-codes/.gitignore"); err != nil || string(ig) != "*\n" || out.Note != "offer-codes/ is git-ignored" {
		t.Fatalf(".gitignore = %q, %v, note %q", ig, err, out.Note)
	}
	if got := k.ASC.RequestsTo(http.MethodGet, "/v1/subscriptionOfferCodeOneTimeUseCodes/{id}/values"); len(got) != 1 || got[0].Path != "/v1/subscriptionOfferCodeOneTimeUseCodes/otN/values" {
		t.Fatalf("values requests = %+v", got)
	}
}

func TestOfferCodesValuesPending(t *testing.T) {
	k := newKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/inAppPurchaseOfferCodeOneTimeUseCodes/{id}", http.StatusInternalServerError, `{"errors":[{"code":"UNEXPECTED_ERROR"}]}`)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptionOfferCodeOneTimeUseCodes/{id}", http.StatusOK, jsonapiDoc(`{"type":"subscriptionOfferCodeOneTimeUseCodes","id":"otN"}`))
	k.ASC.Handle(http.MethodGet, "/v1/subscriptionOfferCodeOneTimeUseCodes/{id}/values", http.StatusNotFound,
		`{"errors":[{"status":"404","code":"NOT_FOUND","title":"not found"}]}`)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, `{"batch_id":"otN"}`))
	out := tooltest.Decode[offerCodesResultOut](t, res)
	if !out.ValuesPending || len(res.Next) != 1 || res.Next[0].Args["batch_id"] != "otN" || len(k.ASC.Mutations()) != 0 {
		t.Fatalf("out = %+v next = %+v", out, res.Next)
	}
}

func TestOfferCodesGenerateCustomCode(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/offerCodes", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionOfferCodes","id":"oc1","attributes":{"name":"Spring"}}]`))
	k.ASC.Handle(http.MethodGet, "/v1/subscriptionOfferCodes/{id}/customCodes", http.StatusOK, jsonapiDoc(`[]`))
	k.ASC.Handle(http.MethodPost, "/v1/subscriptionOfferCodeCustomCodes", http.StatusCreated,
		`{"data":{"type":"subscriptionOfferCodeCustomCodes","id":"ccN","attributes":{"customCode":"HJULSPRING","numberOfCodes":500,"active":true}}}`)

	k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env, `{"product_id":"`+offerTestProduct+`",
		"campaign":"Spring","type":"custom","custom_code":"HJULSPRING","number_of_codes":500,"expiration_date":"2027-03-31","confirm":true}`))
	tooltest.AssertGolden(t, "testdata/offers/custom_code_requests.json", offerMutationBodies(t, k))
	out := tooltest.Decode[offerCodesResultOut](t, res)
	if out.ID != "ccN" || out.OfferCodeID != "oc1" || out.CustomCode != "HJULSPRING" || out.File != "" {
		t.Fatalf("out = %+v", out)
	}
}

func TestOfferCodesCustomRepeatIsAlready(t *testing.T) {
	k := newKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptionOfferCodes/{id}/customCodes", http.StatusOK, jsonapiDoc(
		`[{"type":"subscriptionOfferCodeCustomCodes","id":"cc1","attributes":{"customCode":"HJULSPRING","numberOfCodes":500,"active":true}}]`))
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env,
		`{"offer_code_id":"oc1","type":"custom","custom_code":"hjulspring","number_of_codes":500}`))
	if got := tooltest.Decode[map[string]any](t, res); got["already"] != true || len(k.ASC.Mutations()) != 0 {
		t.Fatalf("result = %v", got)
	}
}

func TestOfferCodesGenerateRejectsBeforeRequests(t *testing.T) {
	k := newKit(t)
	tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env,
		`{"offer_code_id":"oc1","type":"one_time","number_of_codes":5}`), "invalid_arguments")
	if n := len(k.ASC.Requests()); n != 0 {
		t.Fatalf("%d requests", n)
	}
}

func TestOfferParseCodes(t *testing.T) {
	got, err := offerParseCodes([]byte("ABC123\n\nDEF456\n"))
	if err != nil || len(got) != 2 || got[1] != "DEF456" {
		t.Fatalf("got %v, %v", got, err)
	}
}

const offerOneTimeListPath = "/v1/subscriptionOfferCodes/{id}/oneTimeUseCodes"

func offerBatchDoc(id string, n int, exp, created string) string {
	return fmt.Sprintf(`{"type":"subscriptionOfferCodeOneTimeUseCodes","id":%q,"attributes":{"numberOfCodes":%d,"expirationDate":%q,"createdDate":%q,"environment":"PRODUCTION","active":true}}`,
		id, n, exp, created)
}

// Monetization#7: a same-shaped batch minted within the hour (e.g. by a call
// whose outcome was unknown) is returned instead of minting a second one.
func TestOfferCodesOneTimeRecentBatchIsAlready(t *testing.T) {
	k := newKit(t)
	// FakeClock is 2026-01-02T03:04:05Z; this batch is 24 minutes old.
	k.ASC.Handle(http.MethodGet, offerOneTimeListPath, http.StatusOK, jsonapiDoc(
		`[`+offerBatchDoc("ot1", 500, "2026-06-30", "2026-01-02T02:40:00Z")+`]`))
	k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env,
		`{"offer_code_id":"oc1","type":"one_time","number_of_codes":500,"expiration_date":"2026-06-30","confirm":true}`))
	got := tooltest.Decode[map[string]any](t, res)
	if got["already"] != true || got["id"] != "ot1" || len(k.ASC.Mutations()) != 0 {
		t.Fatalf("result = %v, mutations = %v", got, requestLog(k.ASC.Mutations()))
	}
	if len(res.Next) != 1 || res.Next[0].Args["batch_id"] != "ot1" {
		t.Fatalf("next = %+v", res.Next)
	}
}

// Monetization#7: a 5xx on the mint is outcome_unknown and never retried.
func TestOfferCodesOneTimeServerErrorIsOutcomeUnknown(t *testing.T) {
	k := newKit(t)
	k.ASC.Handle(http.MethodGet, offerOneTimeListPath, http.StatusOK, jsonapiDoc(`[]`))
	k.ASC.Handle(http.MethodPost, "/v1/subscriptionOfferCodeOneTimeUseCodes", http.StatusInternalServerError,
		`{"errors":[{"status":"500","code":"UNEXPECTED_ERROR","title":"boom"}]}`)
	k.Elicit(true)
	res := tooltest.Call(t, mustTool(t, "offer_codes_generate"), k.Env,
		`{"offer_code_id":"oc1","type":"one_time","number_of_codes":500,"expiration_date":"2026-06-30","confirm":true}`)
	tooltest.MustFail(t, res, "outcome_unknown")
	if n := len(k.ASC.RequestsTo(http.MethodPost, "/v1/subscriptionOfferCodeOneTimeUseCodes")); n != 1 {
		t.Fatalf("%d mint POSTs, want exactly 1", n)
	}
}

func introDoc(id, terr, mode, dur string, periods int, start string) string {
	s := ""
	if start != "" {
		s = fmt.Sprintf(`,"startDate":%q`, start)
	}
	return fmt.Sprintf(`{"type":"subscriptionIntroductoryOffers","id":%q,"attributes":{"offerMode":%q,"duration":%q,"numberOfPeriods":%d%s},
		"relationships":{"territory":{"data":{"type":"territories","id":%q}}}}`, id, mode, dur, periods, s, terr)
}

// Monetization#4: an intro offer with different terms is a planned change
// (old offer ended on start_date, new one created) behind the human gate,
// never "already".
func TestOffersCreateIntroDifferentTermsReplaces(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/introductoryOffers", http.StatusOK, jsonapiDoc(
		`[`+introDoc("io1", "USA", "FREE_TRIAL", "ONE_WEEK", 1, "2025-06-01")+`]`))
	k.ASC.Handle(http.MethodPatch, "/v1/subscriptionIntroductoryOffers/{id}", http.StatusOK,
		`{"data":{"type":"subscriptionIntroductoryOffers","id":"io1"}}`)
	k.ASC.Handle(http.MethodPost, "/v1/subscriptionIntroductoryOffers", http.StatusCreated,
		`{"data":{"type":"subscriptionIntroductoryOffers","id":"ioN","attributes":{"offerMode":"FREE_TRIAL"}}}`)
	args := `{"product_id":"` + offerTestProduct + `","kind":"intro","mode":"FREE_TRIAL","duration":"ONE_MONTH",
		"start_date":"2026-11-01","prices":[{"territory":"USA"}]`
	prev := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, args+`}`))
	if pv := tooltest.JSON(t, prev.Data); !strings.Contains(pv, `"needs_confirm"`) || strings.Contains(pv, `"already"`) ||
		!strings.Contains(pv, "end the current intro offer on 2026-11-01") || !strings.Contains(pv, "ONE_WEEK") || len(k.ASC.Mutations()) != 0 {
		t.Fatalf("preview = %s", pv)
	}
	k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, args+`,"confirm":true}`))
	equalLines(t, requestLog(k.ASC.Mutations()), []string{
		"PATCH /v1/subscriptionIntroductoryOffers/io1",
		"POST /v1/subscriptionIntroductoryOffers",
	})
	if a := reqAttrs(t, k.ASC.Mutations()[0]); len(a) != 1 || a["endDate"] != "2026-11-01" {
		t.Fatalf("patch attrs = %v", a)
	}
	out := tooltest.Decode[offersCreateOut](t, res)
	if out.Created != 1 || len(out.Skipped) != 0 || strings.Join(out.Ended, ",") != "USA" {
		t.Fatalf("out = %+v", out)
	}
}

// When creating the replacement fails after the old intro offer was ended,
// the error says which offer was ended and when.
func TestOffersCreateIntroReplaceFailureNamesEndedOffer(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/introductoryOffers", http.StatusOK, jsonapiDoc(
		`[`+introDoc("io1", "USA", "FREE_TRIAL", "ONE_WEEK", 1, "2025-06-01")+`]`))
	k.ASC.Handle(http.MethodPatch, "/v1/subscriptionIntroductoryOffers/{id}", http.StatusOK,
		`{"data":{"type":"subscriptionIntroductoryOffers","id":"io1"}}`)
	k.ASC.Handle(http.MethodPost, "/v1/subscriptionIntroductoryOffers", http.StatusUnprocessableEntity,
		`{"errors":[{"status":"422","code":"ENTITY_ERROR","title":"invalid"}]}`)
	k.Elicit(true)
	res := tooltest.Call(t, mustTool(t, "offers_create"), k.Env, `{"product_id":"`+offerTestProduct+`","kind":"intro","mode":"FREE_TRIAL",
		"duration":"ONE_MONTH","start_date":"2026-11-01","prices":[{"territory":"USA"}],"confirm":true}`)
	msg := tooltest.JSON(t, res.Data)
	if !res.IsError || !strings.Contains(msg, "USA intro offer io1") || !strings.Contains(msg, "end on 2026-11-01") || !strings.Contains(msg, "no replacement") {
		t.Fatalf("result = %s", msg)
	}
}

// A 409 on an intro offer create is "skipped" only when a read-back finds
// an identical offer; otherwise it is a conflict error.
func TestOffersCreateIntroConflictWithoutIdenticalIsError(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/introductoryOffers", http.StatusOK, jsonapiDoc(`[]`))
	k.ASC.Handle(http.MethodPost, "/v1/subscriptionIntroductoryOffers", http.StatusConflict, conflictBody)
	k.Elicit(true)
	res := tooltest.Call(t, mustTool(t, "offers_create"), k.Env, `{"product_id":"`+offerTestProduct+`","kind":"intro","mode":"FREE_TRIAL",
		"duration":"ONE_MONTH","prices":[{"territory":"USA"}],"confirm":true}`)
	if !res.IsError || strings.Contains(tooltest.JSON(t, res.Data), "skipped") {
		t.Fatalf("result = %s", tooltest.JSON(t, res.Data))
	}
	if n := len(k.ASC.RequestsTo(http.MethodPost, "/v1/subscriptionIntroductoryOffers")); n != 1 {
		t.Fatalf("POSTs = %d, want 1", n)
	}
}

// Monetization#4: different terms with no start_date can't be scheduled
// around the current offer: refused, nothing written, never "already".
func TestOffersCreateIntroDifferentTermsWithoutStartRefused(t *testing.T) {
	k := offerKit(t)
	k.ASC.Handle(http.MethodGet, "/v1/subscriptions/{id}/introductoryOffers", http.StatusOK, jsonapiDoc(
		`[`+introDoc("io1", "USA", "FREE_TRIAL", "ONE_WEEK", 1, "")+`]`))
	k.Elicit(true)
	body := tooltest.MustFail(t, tooltest.Call(t, mustTool(t, "offers_create"), k.Env, `{"product_id":"`+offerTestProduct+`",
		"kind":"intro","mode":"FREE_TRIAL","duration":"ONE_MONTH","prices":[{"territory":"USA"}],"confirm":true}`), "invalid_arguments")
	if !strings.Contains(body.Message, "USA (FREE_TRIAL ONE_WEEK") || len(k.ASC.Mutations()) != 0 {
		t.Fatalf("body = %+v mutations = %v", body, requestLog(k.ASC.Mutations()))
	}
}

// An intro offer that ended before the requested window doesn't block.
func TestOfferIntroClassifyWindows(t *testing.T) {
	attrs := map[string]any{"offerMode": "FREE_TRIAL", "duration": "ONE_MONTH", "numberOfPeriods": 1}
	ended := tool.Resource{ID: "a", Attributes: map[string]any{
		"offerMode": "FREE_TRIAL", "duration": "ONE_WEEK", "numberOfPeriods": 1.0,
		"startDate": "2025-01-01", "endDate": "2025-06-01",
	}}
	if m, _ := offerIntroClassify([]tool.Resource{ended}, attrs, "", "", "", "2026-01-01"); m != introNone {
		t.Fatalf("ended offer: %v", m)
	}
	same := tool.Resource{ID: "b", Attributes: map[string]any{"offerMode": "FREE_TRIAL", "duration": "ONE_MONTH", "numberOfPeriods": 1.0}}
	if m, _ := offerIntroClassify([]tool.Resource{same}, attrs, "", "", "", "2026-01-01"); m != introSame {
		t.Fatalf("same offer: %v", m)
	}
	future := tool.Resource{ID: "c", Attributes: map[string]any{
		"offerMode": "FREE_TRIAL", "duration": "ONE_WEEK", "numberOfPeriods": 1.0,
		"startDate": "2026-12-01",
	}}
	if m, _ := offerIntroClassify([]tool.Resource{future}, attrs, "", "2026-11-01", "", "2026-01-01"); m != introConflict {
		t.Fatalf("later-starting offer: %v", m)
	}
}
