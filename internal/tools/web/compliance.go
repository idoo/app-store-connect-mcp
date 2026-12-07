package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/idoo/app-store-connect-mcp/internal/tool"
)

func init() {
	tool.Register(tool.New(tool.Meta{Name: "compliance_get", Toolset: tool.Web, Class: tool.Read, Idempotent: true, Title: "Read China mainland app compliance", Description: "Read the app's AI-generated content and Security Assessment answers, verification status and filing details (Apple ID session), and whether CHN is selected for availability (API key)."}, complianceGet))
	tool.Register(tool.New(tool.Meta{Name: "compliance_set", Toolset: tool.Web, Class: tool.Write, Idempotent: true, Confirm: tool.ConfirmByFlag, RequireHuman: true, Title: "Declare China mainland app compliance", Description: "Save a No for either or both China mainland declarations. Omitted answers stay unchanged. Preview, then confirm:true and human approval. For Yes and documents, use App Compliance on the web."}, complianceSet))
}

const (
	aigcKey       = "aigc"
	securityKey   = "security_assessment"
	aigcField     = "9b7945e0-2f19-4b7d-816b-5ab3f12b2777"
	securityField = "889d20c0-1b27-4afc-8b65-72550ffeac1a"
)

// Apple's published form templates and their radio fields, from the App
// Compliance widget's requirement metadata. Requirement and form IDs come
// from the app's live response instead.
var (
	chinaTemplates    = map[string]string{"AIGENERATEFD1DE": aigcKey, "SECURITYASF395E": securityKey}
	chinaAnswers      = map[string]string{aigcKey: aigcField, securityKey: securityField}
	chinaFilingFields = map[string]string{
		"cc3ff3a9-2e13-4a54-8546-52a996e49edb": "filing_type",
		"8548f6e6-286d-4a85-97ff-fca8ce56afdc": "llm_name",
		"7a37b9b3-4d4c-4bad-8159-d13441ef1411": "llm_filing_number",
		"421b8627-62a7-44cb-b183-a824cb065da3": "algorithm_name",
		"9780c7dd-2502-4cf0-bfe7-4b1d735c51de": "algorithm_filing_number",
		"1ba03b26-ab81-4d07-b6f9-12a0e85abf56": "third_party_technology",
	}
	chinaStatuses = map[string]string{
		"PENDING_COLLECT":                "Missing Info",
		"COLLECTED_VERIFY_PENDING":       "Pending Verification",
		"COLLECTED_VERIFY_FAILED":        "Verification Failed",
		"COLLECTED_VERIFIED":             "Active",
		"COLLECTED_VERIFY_NOT_NECESSARY": "Active",
	}
)

type (
	complianceGetIn struct {
		App tool.AppRef `json:"app,omitempty" jsonschema:"name, bundle id, SKU or id; default pinned"`
	}
	chinaDeclaration struct {
		Answer                string                    `json:"answer"`
		Status                string                    `json:"status"`
		AppleStatus           string                    `json:"apple_status,omitempty"`
		Filing                map[string]tool.Untrusted `json:"filing,omitempty"`
		requirementID, formID string
	}
)

type complianceRead struct {
	App      appRef           `json:"app"`
	AIGC     chinaDeclaration `json:"aigc"`
	Security chinaDeclaration `json:"security_assessment"`
	CHN      *bool            `json:"available_in_chn,omitempty"`
	Manual   string           `json:"manual"`
	account  string
}

func (r *complianceRead) declaration(key string) *chinaDeclaration {
	if key == aigcKey {
		return &r.AIGC
	}
	return &r.Security
}

func compliancePage(id string) string {
	return "https://appstoreconnect.apple.com/apps/" + id + "/distribution/compliance"
}

type (
	chinaField struct {
		ID    string `json:"id"`
		Value string `json:"sValue"`
	}
	chinaForm struct {
		ID            string       `json:"id"`
		RequirementID string       `json:"requirementId"`
		EntityID      string       `json:"entityId"`
		Fields        []chinaField `json:"fields"`
	}
)

func readCompliance(ctx context.Context, env *tool.Env, app tool.App) (*complianceRead, error) {
	account, err := tool.PublicProviderID(ctx, env.Portal)
	if err != nil {
		return nil, err
	}
	base := tool.AppCompliancePath + account
	var req struct {
		Data []struct {
			ID, FormName, Status, EntityID, EntityType string
			Countries                                  []string
		} `json:"data"`
	}
	if err = env.Portal.JSON(ctx, http.MethodGet, base+"/requirements?entity_id="+url.QueryEscape(app.ID), nil, &req); err != nil {
		return nil, err
	}
	missing := chinaDeclaration{Answer: "unset", Status: "not_listed"}
	out := &complianceRead{App: newAppRef(app), AIGC: missing, Security: missing, Manual: compliancePage(app.ID), account: account}
	for _, r := range req.Data {
		key, ok := chinaTemplates[r.FormName]
		if !ok || r.EntityID != app.ID || r.EntityType != "APP" || !slices.Contains(r.Countries, "CHN") {
			continue
		}
		d := out.declaration(key)
		if r.ID == "" || d.requirementID != "" {
			return nil, fmt.Errorf("%w: ambiguous %s requirement", tool.ErrUpstreamInvalid, key)
		}
		d.requirementID = r.ID
		d.AppleStatus = r.Status
		d.Status = chinaStatuses[r.Status]
		if d.Status == "" {
			d.Status = "unknown"
		}
	}
	var forms struct {
		Data []chinaForm `json:"data"`
	}
	if err = env.Portal.JSON(ctx, http.MethodGet, base+"/entities/"+url.PathEscape(app.ID)+"/forms", nil, &forms); err != nil {
		return nil, err
	}
	for _, key := range []string{aigcKey, securityKey} {
		d := out.declaration(key)
		if d.requirementID == "" {
			continue
		}
		for _, f := range forms.Data {
			if f.RequirementID != d.requirementID || (f.EntityID != "" && f.EntityID != app.ID) {
				continue
			}
			if f.ID == "" || d.formID != "" {
				return nil, fmt.Errorf("%w: ambiguous collected %s form", tool.ErrUpstreamInvalid, key)
			}
			d.formID = f.ID
			for _, v := range f.Fields {
				if v.ID == chinaAnswers[key] {
					switch v.Value {
					case "YES":
						d.Answer = "yes"
					case "NO":
						d.Answer = "no"
					default:
						d.Answer = "unknown"
					}
				}
				if name := chinaFilingFields[v.ID]; key == aigcKey && name != "" && v.Value != "" {
					if d.Filing == nil {
						d.Filing = map[string]tool.Untrusted{}
					}
					d.Filing[name] = tool.Untrusted(v.Value)
				}
			}
		}
	}
	return out, nil
}

// Apple has no territory filter on the v2 availability relationship.
func chinaAvailable(ctx context.Context, env *tool.Env, id string) (bool, error) {
	a, err := env.ASC.Get(ctx, "/v1/apps/"+url.PathEscape(id)+"/appAvailabilityV2", nil)
	if tool.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	r, ok := a.First()
	if !ok {
		return false, nil
	}
	rows, err := env.ASC.List(ctx, "/v2/appAvailabilities/"+url.PathEscape(r.ID)+"/territoryAvailabilities", tool.ListOptions{Include: []string{"territory"}, Fields: map[string][]string{"territoryAvailabilities": {"available", "territory"}, "territories": {"currency"}}, Limit: 200, MaxItems: 1000})
	if err != nil {
		return false, err
	}
	for _, v := range rows.Data {
		if v.RelID("territory") == "CHN" {
			av, ok := v.Bool("available")
			if !ok {
				return false, fmt.Errorf("%w: CHN availability has no available flag", tool.ErrUpstreamInvalid)
			}
			return av, nil
		}
	}
	return false, nil
}

func complianceGet(ctx context.Context, env *tool.Env, in complianceGetIn) (*tool.Result, error) {
	app, err := env.Resolve.App(ctx, in.App)
	if err != nil {
		return nil, err
	}
	out, err := readCompliance(ctx, env, app)
	if err != nil {
		return nil, err
	}
	av, err := chinaAvailable(ctx, env, app.ID)
	if err != nil {
		return nil, fmt.Errorf("read CHN availability: %w", err)
	}
	out.CHN = &av
	return tool.OK(out), nil
}
