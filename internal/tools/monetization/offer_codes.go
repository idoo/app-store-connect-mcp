package monetization

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"strings"
	"time"

	"github.com/idoo/app-store-connect-mcp/internal/tool"
)

const (
	offerCodeOneTime = "one_time"
	offerCodeCustom  = "custom"
	// offerCodesDir is where one-time code values are written (confined files).
	offerCodesDir = "offer-codes"
)

func init() {
	tool.Register(tool.New(tool.Meta{
		Name: "offer_codes_generate", Toolset: tool.Monetization, Class: tool.Write,
		Confirm: tool.ConfirmByFlag, RequireHuman: true,
		Title: "Generate offer codes",
		Description: "Generate one-time or custom codes for a subscription or IAP campaign. Needs confirm:true and human approval. " +
			"One-time values go only to offer-codes/<batch_id>.csv; batch_id downloads them again.",
		Enums: map[string][]any{"type": {offerCodeOneTime, offerCodeCustom}, "environment": {"PRODUCTION", "SANDBOX"}},
	}, offerCodesGenerate))
}

type offerCodesIn struct {
	App            tool.AppRef `json:"app,omitempty" jsonschema:"name, bundle id, SKU or id; default pinned"`
	OfferCodeID    string      `json:"offer_code_id,omitempty" jsonschema:"campaign id (offers_list); or product_id + campaign"`
	ProductID      string      `json:"product_id,omitempty" jsonschema:"product id (with campaign)"`
	Campaign       string      `json:"campaign,omitempty" jsonschema:"offer-code campaign name"`
	Type           string      `json:"type,omitempty" jsonschema:"one_time or custom; omit with batch_id"`
	NumberOfCodes  int         `json:"number_of_codes,omitempty" jsonschema:"one_time: codes to generate; custom: redemption limit"`
	ExpirationDate string      `json:"expiration_date,omitempty" jsonschema:"YYYY-MM-DD; required for one_time"`
	CustomCode     string      `json:"custom_code,omitempty" jsonschema:"custom: the code customers type"`
	Environment    string      `json:"environment,omitempty" jsonschema:"one_time: default PRODUCTION"`
	BatchID        string      `json:"batch_id,omitempty" jsonschema:"existing one-time batch id: only download its values to a file"`
	tool.ConfirmFlag
}

type offerCodesResultOut struct {
	OfferCodeID    string `json:"offer_code_id,omitempty"`
	Type           string `json:"type"`
	ID             string `json:"id"`
	NumberOfCodes  int    `json:"number_of_codes,omitempty"`
	ExpirationDate string `json:"expiration_date,omitempty"`
	CustomCode     string `json:"custom_code,omitempty"`
	Active         *bool  `json:"active,omitempty"`
	Count          int    `json:"count,omitempty"`
	File           string `json:"file,omitempty"`
	ValuesPending  bool   `json:"values_pending,omitempty"`
	Sensitive      string `json:"sensitive,omitempty"`
	Note           string `json:"note,omitempty"`
}

func offerCodesGenerate(ctx context.Context, env *tool.Env, in offerCodesIn) (*tool.Result, error) {
	if in.BatchID != "" {
		family, err := offerBatchFamily(ctx, env, in.BatchID)
		if err != nil {
			return nil, err
		}
		out := offerCodesResultOut{Type: offerCodeOneTime, ID: in.BatchID}
		return offerCodeValues(ctx, env, &out, family)
	}
	if err := offerCodesValidate(in, env.Clock.Now()); err != nil {
		return nil, err
	}
	campaign, err := offerCodeCampaign(ctx, env, in)
	if err != nil {
		return nil, err
	}
	children, err := campaign.codes(ctx, env, in.Type)
	if err != nil {
		return nil, err
	}
	if campaign.family == iapCodeFamily && in.Type == offerCodeCustom && in.ExpirationDate != "" {
		if err := validateCodeExpiry(in.ExpirationDate, env.Clock.Now()); err != nil {
			return nil, err
		}
	}
	codeID, kind := campaign.id, campaign.family.codeType(in.Type)
	out := offerCodesResultOut{OfferCodeID: codeID, Type: in.Type, NumberOfCodes: in.NumberOfCodes, ExpirationDate: in.ExpirationDate}
	rel := map[string]any{"offerCode": offerOne(campaign.family.offerType(), codeID)}
	preview := func(attrs map[string]any) tool.PlanPreview {
		return tool.PlanPreview{
			Summary:      fmt.Sprintf("generate %s offer code(s) on campaign %s", kind, codeID),
			Affected:     []string{"POST /v1/" + kind, campaign.family.offerType() + " " + codeID},
			Intended:     attrs,
			Irreversible: []string{"generated codes are redeemable by anyone who obtains them until they expire"},
		}
	}
	if in.Type == offerCodeCustom {
		out.CustomCode = in.CustomCode
		if result, err := offerExistingCustom(children, out); result != nil || err != nil {
			return result, err
		}
		attrs := map[string]any{"customCode": in.CustomCode, "numberOfCodes": in.NumberOfCodes}
		if in.ExpirationDate != "" {
			attrs["expirationDate"] = in.ExpirationDate
		}
		wctx, gres := tool.RequireConfirm(ctx, env, in.Confirm, preview(attrs))
		if gres != nil {
			return gres, nil
		}
		r, err := offerPostDoc(wctx, env, "/v1/"+kind, kind, offerDoc(kind, attrs, rel, nil))
		if err != nil {
			if hint := nonApprovedIAPHint(err); hint != nil {
				return nil, hint
			}
			if tool.IsConflict(err) {
				rows, rerr := campaign.codes(ctx, env, offerCodeCustom)
				if rerr == nil {
					if result, err := offerExistingCustom(rows, out); result != nil || err != nil {
						return result, err
					}
				}
			}
			return nil, fmt.Errorf("create custom code: %w", err)
		}
		offerFillCustom(&out, r)
		return tool.OK(out), nil
	}
	attrs := map[string]any{"numberOfCodes": in.NumberOfCodes, "expirationDate": in.ExpirationDate}
	if in.Environment == "" && campaign.family == iapCodeFamily {
		in.Environment = "PRODUCTION"
	}
	if in.Environment != "" {
		attrs["environment"] = in.Environment
	}
	if b, ok := offerRecentBatch(children, in, env.Clock.Now()); ok {
		// Same count, expiry and environment minted within the hour: most
		// likely an earlier call (or one whose outcome was unknown).
		out.ID = b.ID
		if a, ok := b.Bool("active"); ok {
			out.Active = &a
		}
		return tool.Already(out).Warn(fmt.Sprintf("batch %s with the same count and expiry was created at %s; change number_of_codes or "+
			"expiration_date for a second batch", b.ID, b.Str("createdDate"))).
			Then(tool.NextStep{Tool: "offer_codes_generate", Args: map[string]any{"batch_id": b.ID}}), nil
	}
	p := preview(attrs)
	p.Current = map[string]any{"existing_one_time_batches": len(children)}
	wctx, gres := tool.RequireConfirm(ctx, env, in.Confirm, p)
	if gres != nil {
		return gres, nil
	}
	r, err := offerPostDoc(wctx, env, "/v1/"+kind, kind, offerDoc(kind, attrs, rel, nil))
	if err != nil {
		if hint := nonApprovedIAPHint(err); hint != nil {
			return nil, hint
		}
		err = fmt.Errorf("create one-time codes: %w", err)
		if prcUnknown(err) && !errors.Is(err, tool.ErrOutcomeUnknown) {
			// Apple may have minted the batch: never retry blindly. A repeat
			// call finds a batch minted within the hour and returns it.
			err = fmt.Errorf("%w: %w", tool.ErrOutcomeUnknown, err)
		}
		return nil, tool.WithNext(err, tool.NextStep{Tool: "offers_list", Args: map[string]any{"product_id": in.ProductID}})
	}
	out.ID = r.ID
	if a, ok := r.Bool("active"); ok {
		out.Active = &a
	}
	return offerCodeValues(ctx, env, &out, campaign.family)
}

// offerOneTimeWindow is how far back a same-shaped batch counts as the
// result of an earlier generate call.
const offerOneTimeWindow = time.Hour

// offerRecentBatch finds a batch with the requested count, expiry and
// environment created within offerOneTimeWindow of now.
func offerRecentBatch(batches []tool.Resource, in offerCodesIn, now time.Time) (tool.Resource, bool) {
	envName := in.Environment
	if envName == "" {
		envName = "PRODUCTION"
	}
	for _, b := range batches {
		n, _ := b.Int("numberOfCodes")
		if n != in.NumberOfCodes || !strings.HasPrefix(b.Str("expirationDate"), in.ExpirationDate) {
			continue
		}
		if e := b.Str("environment"); e != "" && e != envName {
			continue
		}
		created, err := time.Parse(time.RFC3339, b.Str("createdDate"))
		if err != nil || now.Sub(created) > offerOneTimeWindow {
			continue
		}
		return b, true
	}
	return tool.Resource{}, false
}

// offerCodesValidate checks generate arguments before any request.
func offerCodesValidate(in offerCodesIn, now time.Time) error {
	if in.OfferCodeID == "" && (in.ProductID == "" || in.Campaign == "") {
		return tool.InvalidArgs("pass offer_code_id, or product_id and campaign")
	}
	if in.NumberOfCodes < 1 {
		return tool.InvalidArgs("number_of_codes must be ≥ 1")
	}
	if err := offerDate("expiration_date", in.ExpirationDate); err != nil {
		return err
	}
	switch in.Type {
	case offerCodeOneTime:
		if in.ExpirationDate == "" {
			return tool.InvalidArgs("expiration_date is required for one_time codes")
		}
		if in.CustomCode != "" {
			return tool.InvalidArgs("custom_code applies to type custom only")
		}
		if err := validateBatchSize(in); err != nil {
			return err
		}
		return validateCodeExpiry(in.ExpirationDate, now)
	case offerCodeCustom:
		if c := in.CustomCode; c == "" || strings.ContainsAny(c, " \t\r\n") {
			return tool.InvalidArgs("custom_code is required and must not contain whitespace")
		}
		if in.Environment != "" {
			return tool.InvalidArgs("environment applies to one_time codes only")
		}
	default:
		return tool.InvalidArgs("type must be one_time or custom")
	}
	return nil
}

func offerExistingCustom(rows []tool.Resource, out offerCodesResultOut) (*tool.Result, error) {
	matched := false
	for _, r := range rows {
		if !strings.EqualFold(r.Str("customCode"), out.CustomCode) {
			continue
		}
		matched = true
		active, known := r.Bool("active")
		expiry, _, _ := strings.Cut(r.Str("expirationDate"), "T")
		if n, ok := r.Int("numberOfCodes"); ok && n == out.NumberOfCodes && expiry == out.ExpirationDate && (!known || active) {
			offerFillCustom(&out, r)
			return tool.Already(out), nil
		}
	}
	if matched {
		return nil, tool.InvalidArgs("custom code exists with a different redemption limit, expiry or active state; use another custom_code")
	}
	return nil, nil
}

func offerFillCustom(out *offerCodesResultOut, r tool.Resource) {
	out.ID = r.ID
	if c := r.Str("customCode"); c != "" {
		out.CustomCode = c
	}
	if n, ok := r.Int("numberOfCodes"); ok {
		out.NumberOfCodes = n
	}
	if d := r.Str("expirationDate"); d != "" {
		out.ExpirationDate = d
	}
	if a, ok := r.Bool("active"); ok {
		out.Active = &a
	}
}

// offerCodeValues downloads a one-time batch's code values (CSV) into the
// confined file offer-codes/<batch_id>.csv; the values never reach the agent.
// Apple generates them asynchronously; a 404 or empty file means "not yet".
func offerCodeValues(ctx context.Context, env *tool.Env, out *offerCodesResultOut, family codeFamily) (*tool.Result, error) {
	body, _, err := env.ASC.Download(ctx, tool.Request{
		Path: "/v1/" + family.codeType(offerCodeOneTime) + "/" + url.PathEscape(out.ID) + "/values", Accept: "text/csv",
	})
	if err != nil && !tool.IsNotFound(err) {
		return nil, fmt.Errorf("download code values: %w", err)
	}
	codes, perr := offerParseCodes(body)
	if perr != nil {
		return nil, perr
	}
	if len(codes) == 0 {
		out.ValuesPending = true
		return tool.OK(out).Then(tool.NextStep{Tool: "offer_codes_generate", Args: map[string]any{"batch_id": out.ID}}), nil
	}
	if strings.ContainsAny(out.ID, `/\`) || out.ID == "." || out.ID == ".." {
		return nil, tool.InvalidArgs("batch id %q is not a valid file name", out.ID)
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"code"})
	for _, c := range codes {
		_ = w.Write([]string{c})
	}
	w.Flush()
	if err := ensureOfferCodesIgnored(env.Files); err != nil {
		return nil, err
	}
	name := offerCodesDir + "/" + out.ID + ".csv"
	if err := env.Files.WriteFile(name, buf.Bytes(), 0o600); err != nil {
		return nil, fmt.Errorf("write code values: %w", err)
	}
	if abs, err := env.Files.Resolve(name); err == nil {
		name = abs
	}
	out.Count = len(codes)
	out.File = name
	out.Sensitive = "the file holds redeemable codes; share it only with intended recipients and never paste the values into chat"
	out.Note = offerCodesDir + "/ is git-ignored"
	return tool.OK(out), nil
}

// ensureOfferCodesIgnored writes offer-codes/.gitignore ("*") before the first
// code file so redeemable codes are never committed by accident.
func ensureOfferCodesIgnored(files tool.Files) error {
	name := offerCodesDir + "/.gitignore"
	_, err := files.Stat(name)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check %s: %w", name, err)
	}
	if err := files.WriteFile(name, []byte("*\n"), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// offerParseCodes reads the first column of each CSV record, skipping a
// header row (codes are upper-case; a header has lower-case letters) and
// blanks.
func offerParseCodes(body []byte) ([]string, error) {
	r := csv.NewReader(bytes.NewReader(body))
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true
	var out []string
	for i := 0; ; i++ {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("decode code values: %w", err)
		}
		if len(rec) == 0 {
			continue
		}
		v := strings.TrimSpace(rec[0])
		if v == "" || (i == 0 && v != strings.ToUpper(v)) {
			continue
		}
		out = append(out, v)
	}
}
