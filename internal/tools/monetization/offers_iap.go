package monetization

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/idoo/app-store-connect-mcp/internal/tool"
)

const (
	iapOfferType      = "inAppPurchaseOfferCodes"
	iapOfferPriceType = "inAppPurchaseOfferPrices"
)

var iapOfferEligibles = []any{"NON_SPENDER", "ACTIVE_SPENDER", "CHURNED_SPENDER"}

func iapOfferCustomers(in offersCreateIn) ([]string, error) {
	if in.Mode != "" || in.Duration != "" || in.Periods != 0 || in.AutoRenew != nil || in.OfferEligibility != "" || in.ID != "" || in.StartDate != "" || in.EndDate != "" || in.PaidMonths != 0 || in.LapsedMinMonths != 0 || in.LapsedMaxMonths != 0 || in.WaitMonths != nil || in.Priority != "" {
		return nil, tool.InvalidArgs("IAP offer codes do not take subscription terms or dates; set expiration_date when generating codes")
	}
	if in.Free && (len(in.Prices) != 0 || in.Equalize) {
		return nil, tool.InvalidArgs("free:true covers all available IAP territories; omit prices and equalize")
	}
	if !in.Free && (len(in.Prices) == 0 || in.Equalize && len(in.Prices) != 1) {
		return nil, tool.InvalidArgs("provide prices for a paid IAP offer (one entry for equalize), or use free:true")
	}
	s := make([]string, 0, len(iapOfferEligibles))
	for _, v := range iapOfferEligibles {
		value := v.(string)
		if in.Customers == nil || slices.Contains(in.Customers, value) {
			s = append(s, value)
		}
	}
	if in.Customers != nil && (len(s) == 0 || len(s) != len(in.Customers)) {
		return nil, tool.InvalidArgs("IAP customer_eligibilities must be distinct NON_SPENDER, ACTIVE_SPENDER or CHURNED_SPENDER values")
	}
	return s, nil
}

func iapOfferPrices(ctx context.Context, env *tool.Env, id string, in offersCreateIn) ([]offerPrice, error) {
	prices := make(map[string]offerPrice, len(in.Prices))
	if in.Free {
		// availableInNewTerritories is a future opt-in, not proof all current storefronts are enabled.
		resp, err := env.ASC.Get(ctx, fmt.Sprintf(iapAvail.GetPath, url.PathEscape(id)), nil)
		if err != nil {
			return nil, fmt.Errorf("read IAP availability: %w", err)
		}
		av, ok := resp.First()
		if !ok || av.ID == "" {
			return nil, tool.InvalidArgs("IAP has no availability; set availability with iap_upsert first")
		}
		rows, err := env.ASC.List(ctx, iapAvail.CreatePath+"/"+url.PathEscape(av.ID)+"/availableTerritories", tool.ListOptions{MaxItems: 1000})
		if err != nil {
			return nil, fmt.Errorf("read available IAP territories: %w", err)
		}
		if len(rows.Data) == 0 {
			return nil, tool.InvalidArgs("IAP is not available in any territory")
		}
		for _, r := range rows.Data {
			prices[r.ID] = offerPrice{Territory: r.ID}
		}
	}
	for _, p := range in.Prices {
		t := strings.ToUpper(strings.TrimSpace(p.Territory))
		if !prcTerritoryRE.MatchString(t) || prices[t].Territory != "" || (p.Price == "") == (p.PricePointID == "") {
			return nil, tool.InvalidArgs("each paid price needs a distinct three-letter territory and exactly one of price or price_point_id (got %q)", t)
		}
		ps, err := prcPoints(ctx, env, prcIAP, id, t, "")
		if err != nil {
			return nil, err
		}
		var pp prcPoint
		if p.PricePointID != "" {
			i := slices.IndexFunc(ps, func(v prcPoint) bool { return v.ID == p.PricePointID })
			if i < 0 {
				return nil, tool.InvalidArgs("no IAP price point %q in %s", p.PricePointID, t)
			}
			pp = ps[i]
		} else {
			var exact bool
			pp, exact, err = prcMatch(ps, p.Price, t)
			if err != nil {
				return nil, err
			}
			if !exact {
				return nil, tool.InvalidArgs("no %s IAP price point equals %s; nearest is %s", t, p.Price, pp.CustomerPrice)
			}
		}
		prices[t] = offerPrice{Territory: t, PricePoint: pp.ID, CustomerPrice: pp.CustomerPrice}
		if in.Equalize {
			more, err := prcEqualizations(ctx, env, prcIAP, pp.ID, "")
			if err != nil {
				return nil, err
			}
			for terr, m := range more {
				if terr != t {
					prices[terr] = offerPrice{Territory: terr, PricePoint: m.ID, CustomerPrice: m.CustomerPrice}
				}
			}
		}
	}
	return slices.SortedFunc(maps.Values(prices), func(a, b offerPrice) int { return strings.Compare(a.Territory, b.Territory) }), nil
}

// Read the full collection, not the capped prices linkage on the campaign. With
// include=pricePoint, Apple sends explicit null for free, an ID for paid.
func iapOfferExistingPrices(ctx context.Context, env *tool.Env, id string) (map[string]offerPrice, error) {
	res, err := env.ASC.List(ctx, "/v1/"+iapOfferType+"/"+url.PathEscape(id)+"/prices", tool.ListOptions{
		Include: []string{"territory", "pricePoint"}, MaxItems: 1000,
		Fields: map[string][]string{iapOfferPriceType: {"territory", "pricePoint"}, prcIAP.pointType: {"customerPrice"}},
	})
	if err != nil {
		return nil, fmt.Errorf("read IAP offer prices: %w", err)
	}
	inc := tool.IndexIncluded(res.Included)
	out := make(map[string]offerPrice, len(res.Data))
	for _, r := range res.Data {
		t, point := r.RelID("territory"), r.RelID("pricePoint")
		if _, present := r.Rel["pricePoint"]; !present || t == "" {
			return nil, fmt.Errorf("IAP offer %s price %s missing territory or pricePoint", id, r.ID)
		}
		out[t] = offerPrice{Territory: t, PricePoint: point, CustomerPrice: inc[prcIAP.pointType+"/"+point].Str("customerPrice")}
	}
	return out, nil
}

type iapOfferResult struct {
	App         tool.App       `json:"app"`
	ProductID   string         `json:"product_id"`
	ID          string         `json:"id"`
	Name        tool.Untrusted `json:"name"`
	Customers   []string       `json:"customer_eligibilities"`
	Territories int            `json:"territories"`
	Free        bool           `json:"free"`
}

func (o iapOfferResult) result(id string, already bool) *tool.Result {
	o.ID = id
	var res *tool.Result
	if already {
		res = tool.Already(o)
	} else {
		res = tool.OK(o)
	}
	res.Then(tool.NextStep{Tool: "offer_codes_generate", Args: map[string]any{"app": o.App.ID, "offer_code_id": id, "type": offerCodeOneTime}})
	return res
}

func (o iapOfferResult) existing(ctx context.Context, env *tool.Env, iapID string, prices []offerPrice) (*tool.Result, error) {
	rows, err := env.ASC.List(ctx, "/v2/inAppPurchases/"+url.PathEscape(iapID)+"/offerCodes", tool.ListOptions{
		Fields: map[string][]string{iapOfferType: {"name", "customerEligibilities", "active"}},
	})
	if err != nil {
		return nil, fmt.Errorf("list IAP offers: %w", err)
	}
	for _, r := range rows.Data {
		if r.Text("name") != o.Name {
			continue
		}
		clash := func(why string) error {
			return tool.InvalidArgs("IAP offer %q (id %s): %s; campaigns cannot be edited, use another name", tool.SanitizeText(string(o.Name)), r.ID, why)
		}
		if active, ok := r.Bool("active"); ok && !active {
			return nil, clash("existing campaign is inactive")
		}
		a, _ := r.Attributes["customerEligibilities"].([]any)
		if len(a) != len(o.Customers) || !allIAPOfferCustomers(a, o.Customers) {
			return nil, clash(fmt.Sprintf("customerEligibilities is %v, requested %v", a, o.Customers))
		}
		have, err := iapOfferExistingPrices(ctx, env, r.ID)
		if err != nil {
			return nil, err
		}
		diff := offerPriceDiff(have, prices)
		if o.Free {
			for _, p := range prices {
				if h := have[p.Territory]; h.PricePoint != "" {
					diff = append(diff, fmt.Sprintf("%s is paid (%s), requested free", p.Territory, h.PricePoint))
				}
			}
		}
		if len(diff) != 0 {
			return nil, clash(strings.Join(diff, "; "))
		}
		return o.result(r.ID, true), nil
	}
	return nil, nil
}

func allIAPOfferCustomers(have []any, want []string) bool {
	for _, c := range want {
		if !slices.Contains(have, any(c)) {
			return false
		}
	}
	return true
}

func (o iapOfferResult) preview(iapID string, prices []offerPrice) tool.PlanPreview {
	terms := []string{"name: " + string(o.Name), "customerEligibilities: " + strings.Join(o.Customers, ", ")}
	labels := make([]string, len(prices))
	for i, p := range prices {
		labels[i] = p.Territory
		if !o.Free {
			labels[i] += " " + p.CustomerPrice + " (" + p.PricePoint + ")"
		}
	}
	label := "prices"
	if o.Free {
		label = fmt.Sprintf("free in %d territories", len(prices))
	}
	terms = append(terms, label+": "+strings.Join(labels, ", "))
	return tool.PlanPreview{
		Summary: "create an IAP offer code campaign", Affected: []string{"POST /v1/" + iapOfferType, "IAP " + o.ProductID + " (" + iapID + ")"},
		Intended: terms, Irreversible: []string{"offer terms cannot be edited after creation"},
	}
}

func iapOfferCreate(ctx context.Context, env *tool.Env, app tool.App, in offersCreateIn) (*tool.Result, error) {
	iap, _, found, err := iapFind(ctx, env, app.ID, in.ProductID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, &tool.ErrNotFound{Kind: "product", Ref: in.ProductID, Hint: "no subscription or IAP has this product id", Next: []tool.NextStep{{Tool: "subscriptions_list"}, {Tool: "iap_list"}}}
	}
	customers, err := iapOfferCustomers(in)
	if err != nil {
		return nil, err
	}
	prices, err := iapOfferPrices(ctx, env, iap.ID, in)
	if err != nil {
		return nil, err
	}
	out := iapOfferResult{App: app, ProductID: in.ProductID, Name: tool.Untrusted(in.Name), Customers: customers, Territories: len(prices), Free: in.Free}
	if res, err := out.existing(ctx, env, iap.ID, prices); res != nil || err != nil {
		return res, err
	}
	wctx, preview := tool.RequireConfirmTarget(ctx, env, in.Confirm, iap.ID, out.preview(iap.ID, prices))
	if preview != nil {
		return preview, nil
	}
	links := make([]any, 0, len(prices))
	included := make([]any, 0, len(prices))
	for _, p := range prices {
		id := "${p" + p.Territory + "}"
		rels := map[string]any{"territory": offerOne("territories", p.Territory)}
		if p.PricePoint != "" {
			rels["pricePoint"] = offerOne(prcIAP.pointType, p.PricePoint)
		}
		links = append(links, map[string]any{"type": iapOfferPriceType, "id": id})
		included = append(included, map[string]any{"type": iapOfferPriceType, "id": id, "relationships": rels})
	}
	doc := offerDoc(iapOfferType, map[string]any{"name": in.Name, "customerEligibilities": customers}, map[string]any{
		"inAppPurchase": offerOne("inAppPurchases", iap.ID), "prices": map[string]any{"data": links},
	}, included)
	r, err := offerPostDoc(wctx, env, "/v1/"+iapOfferType, iapOfferType, doc)
	if err != nil {
		if tool.IsConflict(err) {
			if res, recheck := out.existing(ctx, env, iap.ID, prices); res != nil || recheck != nil {
				return res, recheck
			}
		}
		return nil, tool.WithNext(fmt.Errorf("create IAP offer: %w", err), tool.NextStep{Tool: "offers_list", Args: map[string]any{"app": app.ID, "product_id": in.ProductID}})
	}
	return out.result(r.ID, false), nil
}
