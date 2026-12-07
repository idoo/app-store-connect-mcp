package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/idoo/app-store-connect-mcp/internal/tool"
	"github.com/idoo/app-store-connect-mcp/internal/tool/tooltest"
)

const (
	cnReq    = tool.AppCompliancePath + mdAccount + "/requirements?entity_id=" + appID
	cnForms  = tool.AppCompliancePath + mdAccount + "/entities/" + appID + "/forms"
	cnFormID = "9a000000-9999-aaaa-9999-abcd01234567"
)

func chinaKit(t *testing.T, forms *string) *tooltest.Kit {
	t.Helper()
	k := kit(t)
	k.Portal.HandleJSON(http.MethodGet, "/olympus/v1/session", `{"provider":{"publicProviderId":"`+mdAccount+`"}}`)
	k.Portal.HandleJSON(http.MethodGet, cnReq, `{"data":[{"id":"req-a","formName":"AIGENERATEFD1DE","status":"PENDING_COLLECT","entityId":"100","entityType":"APP","countries":["CHN"]},{"id":"req-s","formName":"SECURITYASF395E","status":"PENDING_COLLECT","entityId":"100","entityType":"APP","countries":["CHN"]}]}`)
	k.Portal.Handle(http.MethodGet, cnForms, func(tooltest.PortalCall) (string, error) { return *forms, nil })
	return k
}

func TestChinaComplianceRead(t *testing.T) {
	forms := `{"data":[{"id":"` + cnFormID + `","requirementId":"req-a","fields":[{"id":"` + aigcField + `","sValue":"YES"},{"id":"8548f6e6-286d-4a85-97ff-fca8ce56afdc","sValue":"Example model"},{"id":"26409b67-16de-42de-87b8-4295e5fecd3f","fileContent":{"fileData":"private contents"}}]}]}`
	k := chinaKit(t, &forms).ReadOnly()
	k.ASC.Handle("GET", "/v1/apps/{id}/appAvailabilityV2", 200, `{"data":{"type":"appAvailabilities","id":"av-1"}}`)
	k.ASC.Handle("GET", "/v2/appAvailabilities/{id}/territoryAvailabilities", 200, `{"data":[{"type":"territoryAvailabilities","id":"us","attributes":{"available":false},"relationships":{"territory":{"data":{"type":"territories","id":"USA"}}}},{"type":"territoryAvailabilities","id":"cn","attributes":{"available":true},"relationships":{"territory":{"data":{"type":"territories","id":"CHN"}}}}]}`)
	res := tooltest.MustOK(t, tooltest.Call(t, mustTool(t, "compliance_get"), k.Env, `{"app":"100"}`))
	out := tooltest.Decode[complianceRead](t, res)
	if out.CHN == nil || !*out.CHN || out.AIGC.Answer != "yes" || out.AIGC.Filing["llm_name"] != "Example model" || out.Security.Answer != "unset" || out.Security.Status != "Missing Info" || strings.Contains(tooltest.JSON(t, res), "private contents") {
		t.Fatal(tooltest.JSON(t, res))
	}
}

func TestChinaComplianceSave(t *testing.T) {
	set := mustTool(t, "compliance_set")
	forms := "{}"
	k := chinaKit(t, &forms)
	writes := 0
	k.Portal.Handle(http.MethodPost, cnForms, func(c tooltest.PortalCall) (string, error) {
		writes++
		var got chinaSave
		if err := json.Unmarshal([]byte(c.Body), &got); err != nil {
			t.Fatal(err)
		}
		want := chinaSave{AccountID: mdAccount, EntityID: appID, RequirementID: "req-s", Fields: []chinaField{{securityField, "NO"}}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("sent %s", c.Body)
		}
		forms = `{"data":[{"id":"` + cnFormID + `","requirementId":"req-s","fields":[{"id":"` + securityField + `","sValue":"NO"}]}]}`
		return "", tool.ErrOutcomeUnknown
	})
	preview := `{"app":"100","security_assessment":false}`
	confirm := `{"app":"100","security_assessment":false,"confirm":true}`
	for _, in := range []string{`{"app":"100"}`, `{"app":"100","aigc":true,"security_assessment":false}`} {
		tooltest.MustFail(t, tooltest.Call(t, set, k.Env, in), tool.ErrInvalidArgs.Code)
	}
	tooltest.MustOK(t, tooltest.Call(t, set, k.Env, preview))
	tooltest.MustFail(t, tooltest.Call(t, set, k.Env, confirm), tool.ErrHumanRequired.Code)
	if writes != 0 {
		t.Fatal("preview/refusal wrote a declaration")
	}
	tooltest.MustOK(t, tooltest.Call(t, set, k.Env, preview))
	prompt := k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, set, k.Env, confirm))
	if len(*prompt) != 1 || !strings.Contains((*prompt)[0], "security_assessment = No") || !strings.Contains(tooltest.JSON(t, res), `"saved"`) {
		t.Fatal(tooltest.JSON(t, res))
	}
	res = tooltest.MustOK(t, tooltest.Call(t, set, k.Env, confirm))
	if !strings.Contains(tooltest.JSON(t, res), `"already":true`) || writes != 1 {
		t.Fatal(tooltest.JSON(t, res))
	}
}

func TestChinaCompliancePartialSave(t *testing.T) {
	forms := "{}"
	k := chinaKit(t, &forms)
	set := mustTool(t, "compliance_set")
	k.Portal.Handle(http.MethodPost, cnForms, func(c tooltest.PortalCall) (string, error) {
		if strings.Contains(c.Body, "req-s") {
			return "", errors.New("write refused")
		}
		forms = `{"data":[{"id":"` + cnFormID + `","requirementId":"req-a","fields":[{"id":"` + aigcField + `","sValue":"NO"}]}]}`
		return "{}", nil
	})
	tooltest.MustOK(t, tooltest.Call(t, set, k.Env, `{"app":"100","aigc":false,"security_assessment":false}`))
	k.Elicit(true)
	res := tooltest.MustOK(t, tooltest.Call(t, set, k.Env, `{"app":"100","aigc":false,"security_assessment":false,"confirm":true}`))
	b := tooltest.JSON(t, res)
	if !strings.Contains(b, `"outcome":"saved"`) || !strings.Contains(b, `"outcome":"error"`) || len(res.Meta.Warnings) == 0 {
		t.Fatal(b)
	}
}

func TestChinaComplianceChangingYesNeedsFreshPreview(t *testing.T) {
	const preview = `{"app":"100","aigc":false}`
	const confirm = `{"app":"100","aigc":false,"confirm":true}`
	set := mustTool(t, "compliance_set")
	forms := "{}"
	k := chinaKit(t, &forms)
	tooltest.MustOK(t, tooltest.Call(t, set, k.Env, preview))
	// A colleague supplied a filing after the preview. The old approval
	// must not silently switch from creating a form to erasing that filing.
	forms = `{"data":[{"id":"` + cnFormID + `","requirementId":"req-a","fields":[{"id":"` + aigcField + `","sValue":"YES"},{"id":"8548f6e6-286d-4a85-97ff-fca8ce56afdc","sValue":"Example filing"}]}]}`
	k.Elicit(true)
	tooltest.MustFail(t, tooltest.Call(t, set, k.Env, confirm), tool.ErrPreviewRequired.Code)
	res := tooltest.MustOK(t, tooltest.Call(t, set, k.Env, preview))
	if !strings.Contains(tooltest.JSON(t, res), "Example filing") {
		t.Fatal("replacement preview omitted the existing filing")
	}
	k.Portal.Handle(http.MethodPut, cnForms+"/"+cnFormID, func(c tooltest.PortalCall) (string, error) {
		want := chinaSave{mdAccount, appID, "req-a", cnFormID, []chinaField{{aigcField, "NO"}}}
		var got chinaSave
		if err := json.Unmarshal([]byte(c.Body), &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("wrong replacement body: %s", c.Body)
		}
		forms = `{"data":[{"id":"` + cnFormID + `","requirementId":"req-a","fields":[{"id":"` + aigcField + `","sValue":"NO"}]}]}`
		return "{}", nil
	})
	res = tooltest.MustOK(t, tooltest.Call(t, set, k.Env, confirm))
	if !strings.Contains(tooltest.JSON(t, res), `"outcome":"saved"`) {
		t.Fatal(tooltest.JSON(t, res))
	}
}
