package monetization

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/idoo/app-store-connect-mcp/internal/applemeta"
	"github.com/idoo/app-store-connect-mcp/internal/tool"
)

// The two Apple resource families have the same relationships and code attributes.
type codeFamily string

const (
	iapCodeFamily          codeFamily = "inAppPurchaseOfferCode"
	subscriptionCodeFamily codeFamily = "subscriptionOfferCode"
)

func (f codeFamily) offerType() string { return string(f) + "s" }

func (f codeFamily) codeType(kind string) string {
	if kind == offerCodeCustom {
		return string(f) + "CustomCodes"
	}
	return string(f) + "OneTimeUseCodes"
}

type codeCampaign struct {
	id     string
	family codeFamily
}

func offerCodeCampaign(ctx context.Context, env *tool.Env, in offerCodesIn) (codeCampaign, error) {
	if in.OfferCodeID != "" {
		return codeCampaign{id: in.OfferCodeID}, nil
	}
	app, err := env.Resolve.App(ctx, in.App)
	if err != nil {
		return codeCampaign{}, err
	}
	sub, found, err := offerFindSub(ctx, env, app.ID, in.ProductID)
	if err != nil {
		return codeCampaign{}, err
	}
	if found {
		r, _, ok, err := offerExisting(ctx, env, sub.ID, offerKindCode, func(r tool.Resource) bool { return string(r.Text("name")) == in.Campaign })
		if err != nil {
			return codeCampaign{}, err
		}
		if ok {
			return codeCampaign{id: r.ID, family: subscriptionCodeFamily}, nil
		}
	} else {
		iap, _, found, err := iapFind(ctx, env, app.ID, in.ProductID)
		if err != nil {
			return codeCampaign{}, err
		}
		if !found {
			return codeCampaign{}, &tool.ErrNotFound{Kind: "product", Ref: in.ProductID, Next: []tool.NextStep{{Tool: "iap_list"}, {Tool: "subscriptions_list"}}}
		}
		// The IAP relationship accepts filter[territory], not filter[name].
		rows, err := env.ASC.List(ctx, "/v2/inAppPurchases/"+url.PathEscape(iap.ID)+"/offerCodes", tool.ListOptions{
			Fields: map[string][]string{iapCodeFamily.offerType(): {"name"}},
		})
		if err != nil {
			return codeCampaign{}, fmt.Errorf("list IAP campaigns: %w", err)
		}
		for _, r := range rows.Data {
			if string(r.Text("name")) == in.Campaign {
				return codeCampaign{id: r.ID, family: iapCodeFamily}, nil
			}
		}
	}
	return codeCampaign{}, &tool.ErrNotFound{
		Kind: "offer code campaign", Ref: in.Campaign, Hint: "create it with offers_create kind offer_code",
		Next: []tool.NextStep{{Tool: "offers_list", Args: map[string]any{"app": app.ID, "product_id": in.ProductID}}},
	}
}

// codes resolves an opaque campaign id while doing the read needed for idempotency.
// A failed authorization or transient failure is not evidence of another family.
func (c *codeCampaign) codes(ctx context.Context, env *tool.Env, kind string) ([]tool.Resource, error) {
	child := "oneTimeUseCodes"
	fields := []string{"numberOfCodes", "expirationDate", "createdDate", "environment", "active"}
	if kind == offerCodeCustom {
		child = "customCodes"
		fields = []string{"customCode", "numberOfCodes", "expirationDate", "active"}
	}
	list := func(f codeFamily) (*tool.ListResult, error) {
		return env.ASC.List(ctx, "/v1/"+f.offerType()+"/"+url.PathEscape(c.id)+"/"+child, tool.ListOptions{Fields: map[string][]string{f.codeType(kind): fields}})
	}
	f := c.family
	if f == "" {
		f = subscriptionCodeFamily
	}
	rows, err := list(f)
	if c.family == "" && tool.IsNotFound(err) {
		f = iapCodeFamily
		rows, err = list(f)
	}
	if err != nil {
		return nil, fmt.Errorf("list campaign %s: %w", child, err)
	}
	c.family = f
	return rows.Data, nil
}

// Apple can return 500, rather than 404, when a valid batch id belongs to
// the other family. Probe metadata, not /values (which can also be pending).
func offerBatchFamily(ctx context.Context, env *tool.Env, id string) (codeFamily, error) {
	get := func(f codeFamily) error {
		_, err := env.ASC.Get(ctx, "/v1/"+f.codeType(offerCodeOneTime)+"/"+url.PathEscape(id), nil)
		return err
	}
	err := get(iapCodeFamily)
	if err == nil {
		return iapCodeFamily, nil
	}
	if tool.IsNotFound(err) || tool.APIStatus(err) == http.StatusInternalServerError {
		subErr := get(subscriptionCodeFamily)
		if subErr == nil {
			return subscriptionCodeFamily, nil
		}
		if !tool.IsNotFound(subErr) || tool.IsNotFound(err) {
			err = subErr
		}
	}
	return "", fmt.Errorf("resolve one-time code batch: %w", err)
}

func validateBatchSize(in offerCodesIn) error {
	if in.Environment == "SANDBOX" {
		if in.NumberOfCodes < 10 || in.NumberOfCodes > 10000 {
			return tool.InvalidArgs("sandbox batches need 10 to 10000 codes")
		}
	} else {
		switch in.NumberOfCodes {
		case 500, 1000, 1500, 2000, 2500, 5000, 7500, 10000, 15000, 20000, 25000:
		default:
			return tool.InvalidArgs("production batch size must be 500, 1000, 1500, 2000, 2500, 5000, 7500, 10000, 15000, 20000 or 25000")
		}
	}
	return nil
}

func validateCodeExpiry(expiry string, now time.Time) error {
	now = now.In(applemeta.Pacific())
	// Clamp the last day to the target month (August 31 + 6 months is February 28/29).
	y, m, d := now.Date()
	last := time.Date(y, m+7, 0, 0, 0, 0, 0, now.Location())
	limit := time.Date(y, m+6, min(d, last.Day()), 0, 0, 0, 0, now.Location())
	if expiry <= now.Format(time.DateOnly) || expiry > limit.Format(time.DateOnly) {
		return tool.InvalidArgs("expiration_date must be in the future and at most six months away")
	}
	return nil
}

func nonApprovedIAPHint(err error) error {
	var ae *tool.APIError
	if errors.As(err, &ae) && ae.Status == http.StatusConflict && ae.Code == "STATE_ERROR.NON_APPROVED_IAP" {
		hinted := *ae
		hinted.Hint = "Production codes require an APPROVED in-app purchase and an app version live (Ready for Distribution). Test earlier with one_time codes and environment SANDBOX."
		return &hinted
	}
	return nil
}
