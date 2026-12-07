package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/idoo/app-store-connect-mcp/internal/tool"
)

type complianceSetIn struct {
	App      tool.AppRef `json:"app,omitempty" jsonschema:"name, bundle id, SKU or id; default pinned"`
	AIGC     *bool       `json:"aigc,omitempty" jsonschema:"false declares no AI-generated or synthetic services in China mainland; omit to keep unchanged"`
	Security *bool       `json:"security_assessment,omitempty" jsonschema:"false declares no features requiring a Security Assessment in China mainland; omit to keep unchanged"`
	tool.ConfirmFlag
}
type (
	chinaSave struct {
		AccountID     string       `json:"accountId"`
		EntityID      string       `json:"entityId"`
		RequirementID string       `json:"requirementId"`
		FormID        string       `json:"formId,omitempty"`
		Fields        []chinaField `json:"fields"`
	}
	chinaStep struct {
		Declaration string           `json:"declaration"`
		Current     chinaDeclaration `json:"current"`
		Body        chinaSave        `json:"body"`
	}
	chinaOutcome struct {
		Declaration string          `json:"declaration"`
		Outcome     string          `json:"outcome"`
		Error       *tool.ErrorBody `json:"error,omitempty"`
	}
)

func complianceSet(ctx context.Context, env *tool.Env, in complianceSetIn) (*tool.Result, error) {
	if in.AIGC == nil && in.Security == nil {
		return nil, tool.InvalidArgs("supply aigc or security_assessment (or both); omitted answers stay unchanged")
	}
	app, err := env.Resolve.App(ctx, in.App)
	if err != nil {
		return nil, err
	}
	if (in.AIGC != nil && *in.AIGC) || (in.Security != nil && *in.Security) {
		return nil, tool.InvalidArgs("a Yes declaration needs filing details or supporting documents; use App Compliance: %s", compliancePage(app.ID))
	}
	before, err := readCompliance(ctx, env, app)
	if err != nil {
		return nil, err
	}
	var steps []chinaStep
	var items []chinaOutcome
	already := 0
	for _, key := range []string{aigcKey, securityKey} {
		if key == aigcKey && in.AIGC == nil || key == securityKey && in.Security == nil {
			continue
		}
		d := before.declaration(key)
		if d.Answer == "no" {
			already++
			items = append(items, chinaOutcome{Declaration: key, Outcome: "already"})
			continue
		}
		if d.requirementID == "" || d.Status == "Pending Verification" || d.Status == "unknown" || d.Answer == "unknown" || (d.formID == "" && d.AppleStatus != "PENDING_COLLECT") || (d.formID != "" && d.Answer == "unset") {
			return nil, tool.InvalidArgs("cannot safely change %s (%s, answer %s); review it on %s", key, d.Status, d.Answer, before.Manual)
		}
		steps = append(steps, chinaStep{key, *d, chinaSave{before.account, app.ID, d.requirementID, d.formID, []chinaField{{chinaAnswers[key], "NO"}}}})
	}
	if len(steps) == 0 {
		return tool.Already(before), nil
	}
	affected := make([]string, 0, len(steps))
	for _, s := range steps {
		affected = append(affected, fmt.Sprintf("app %s: %s = No (China mainland)", app.ID, s.Declaration))
	}
	p := tool.PlanPreview{Summary: fmt.Sprintf("Declare No for the selected China mainland features of %s", app.Name), Affected: affected, Intended: steps, Warnings: []string{"These are regulatory statements in your name. Choose No only for features absent, disabled or geoblocked in China mainland. Replacing a Yes removes the previous filing details and documents from the declaration."}}
	wctx, res := tool.RequirePreviewedHumanTarget(ctx, env, in.Confirm, steps, p)
	if res != nil {
		return res, nil
	}
	var errs []error
	done := 0
	for _, s := range steps {
		item := chinaOutcome{Declaration: s.Declaration, Outcome: "not_attempted"}
		if len(errs) == 0 {
			err = saveChinaNo(wctx, env, app, s)
			if err != nil {
				outcome, b := tool.ItemError(err)
				item.Outcome, item.Error = outcome, &b
				errs = append(errs, err)
			} else {
				item.Outcome = "saved"
				done++
			}
		}
		items = append(items, item)
	}
	return tool.Batch(map[string]any{"app": newAppRef(app), "items": items}, done, already, errs, tool.NextStep{Tool: "compliance_get", Args: map[string]any{"app": app.ID}}), nil
}

func saveChinaNo(ctx context.Context, env *tool.Env, app tool.App, s chinaStep) error {
	b := s.Body
	path := tool.AppCompliancePath + b.AccountID + "/entities/" + url.PathEscape(app.ID) + "/forms"
	method := http.MethodPost
	if b.FormID != "" {
		method = http.MethodPut
		path += "/" + url.PathEscape(b.FormID)
	}
	err := env.Portal.JSON(ctx, method, path, b, nil)
	if err != nil && !errors.Is(err, tool.ErrOutcomeUnknown) {
		return err
	}
	// Confirm independently; a lost response never triggers a second mutation.
	after, readErr := readCompliance(ctx, env, app)
	if readErr == nil && after.declaration(s.Declaration).Answer == "no" {
		return nil
	}
	if err != nil {
		return err
	}
	if readErr != nil {
		return fmt.Errorf("%w: declaration sent but read-back failed: %v", tool.ErrOutcomeUnknown, readErr)
	}
	return fmt.Errorf("%w: declaration sent but Apple does not yet report No", tool.ErrOutcomeUnknown)
}
