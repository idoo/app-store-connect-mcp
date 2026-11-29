package release

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/idoo/app-store-connect-mcp/internal/applemeta"
	"github.com/idoo/app-store-connect-mcp/internal/tool"
	"github.com/idoo/app-store-connect-mcp/internal/tools/assetlib"
)

// productsMax is the pagination ceiling for product lists (Apple's 5000 cap).
const productsMax = 5000

// appOut is a resolved app in tool output; the name is third-party text.
type appOut struct {
	ID        string          `json:"id"`
	BundleID  string          `json:"bundle_id"`
	Name      tool.Untrusted  `json:"name"`
	SKU       string          `json:"sku,omitempty"`
	Platforms []tool.Platform `json:"platforms,omitempty"`
}

func newAppOut(a tool.App) appOut {
	return appOut{ID: a.ID, BundleID: a.BundleID, Name: tool.Untrusted(a.Name), SKU: a.SKU, Platforms: a.Platforms}
}

type statusIn struct {
	App       tool.AppRef     `json:"app,omitempty" jsonschema:"name, bundle id, SKU or id; default pinned"`
	Platform  tool.Platform   `json:"platform,omitempty"`
	Version   tool.VersionRef `json:"version,omitempty" jsonschema:"editable (default), live or a version"`
	Desired   *releaseDesired `json:"desired,omitempty"`
	CheckURLs bool            `json:"check_urls,omitempty" jsonschema:"probe listing URLs"`
}

func init() {
	tool.Register(tool.New(tool.Meta{
		Name: "release_status", Toolset: tool.Release, Class: tool.Read, Idempotent: true,
		Title: "Release readiness and preflight", UI: "release",
		Description: "Preflight a version: build, compliance, What's New, listing, screenshots, review contact, age rating, " +
			"pricing, products, submission. desired returns release_prepare/release_submit plan_ids.",
		Enums: map[string][]any{
			"platform":             {"IOS", "MAC_OS", "TV_OS", "VISION_OS"},
			"desired.release_type": {releaseManual, releaseAfterApproval, releaseScheduled},
		},
	}, releaseStatus))
}

type statusVersion struct {
	ID              string        `json:"id,omitempty"`
	String          string        `json:"string"`
	AppVersionState string        `json:"app_version_state,omitempty"`
	Platform        tool.Platform `json:"platform"`
	ReleaseType     string        `json:"release_type,omitempty"`
	Exists          bool          `json:"exists"`
}

// statusOption is an optional follow-up the user may choose; it is never a
// fix and never a `next` step.
type statusOption struct {
	Tool   string         `json:"tool"`
	Args   map[string]any `json:"args,omitempty"`
	Reason string         `json:"reason"`
	// Locked/Unlock mirror tool.NextStep: set when Tool is hidden because
	// writes are disabled.
	Locked string         `json:"locked,omitempty"`
	Unlock *tool.NextStep `json:"unlock,omitempty"`
}

// statusInFlight is a submitted-but-unreleased version reported when no
// editable version exists.
type statusInFlight struct {
	ID              string         `json:"id"`
	String          string         `json:"string"`
	AppVersionState string         `json:"app_version_state"`
	Options         []statusOption `json:"options,omitempty"`
}

type statusBuild struct {
	ID                      string `json:"id"`
	Number                  string `json:"number"`
	ProcessingState         string `json:"processing_state"`
	Expired                 bool   `json:"expired,omitempty"`
	UsesNonExemptEncryption *bool  `json:"uses_non_exempt_encryption"`
}

// Release phases (statusSummary.Phase).
const (
	phasePreparing      = "preparing"
	phaseMissing        = "no_version"
	phaseInReview       = "in_review"
	phasePendingRelease = "pending_release"
	phaseReleased       = "released"
)

type statusSummary struct {
	OK     int    `json:"ok"`
	Warn   int    `json:"warn"`
	Block  int    `json:"block"`
	Info   int    `json:"info,omitempty"`
	Manual int    `json:"manual,omitempty"`
	Phase  string `json:"phase"`
	// Ready (no blocks) is reported only while a version is being prepared.
	Ready *bool `json:"ready,omitempty"`
}

type statusPlan struct {
	Changes        []string `json:"changes"`
	SkippedLocales []string `json:"skipped_locales,omitempty"`
	Notes          []string `json:"notes,omitempty"`
	PreparePlanID  string   `json:"prepare_plan_id,omitempty"`
	SubmitPlanID   string   `json:"submit_plan_id,omitempty"`
	// missingBuild is the desired_build check when desired.build matched
	// nothing; the plan then omits the build step.
	missingBuild *check
}

type statusOut struct {
	App          appOut          `json:"app"`
	Version      statusVersion   `json:"version"`
	InFlight     *statusInFlight `json:"in_flight,omitempty"`
	Build        *statusBuild    `json:"build,omitempty"`
	Checks       []check         `json:"checks"`
	Submission   map[string]any  `json:"submission,omitempty"`
	PhasedState  string          `json:"phased_release,omitempty"`
	Summary      statusSummary   `json:"summary"`
	Plan         *statusPlan     `json:"plan,omitempty"`
	AppStoreLink string          `json:"app_store_connect"`
	// PlatformInferred is set when no platform was passed; OtherPlatforms
	// then lists the app's active versions on the platforms not inspected.
	PlatformInferred bool            `json:"platform_inferred,omitempty"`
	OtherPlatforms   []otherPlatform `json:"other_platforms,omitempty"`
}

// otherPlatform is an editable or in-flight version on a platform that
// release_status did not inspect.
type otherPlatform struct {
	Platform string `json:"platform"`
	Version  string `json:"version"`
	State    string `json:"state"`
}

// activeVersionStates are the editable and in-flight AppVersionState values.
var activeVersionStates = append([]string{
	"PREPARE_FOR_SUBMISSION", "DEVELOPER_REJECTED", "REJECTED", "METADATA_REJECTED",
	"INVALID_BINARY", "READY_FOR_REVIEW", "WAITING_FOR_EXPORT_COMPLIANCE",
}, lockedStates...)

// otherPlatforms lists the app's active versions on platforms other than
// the inspected one, so an inferred platform never hides a ready release.
func otherPlatforms(ctx context.Context, env *tool.Env, appID string, platform tool.Platform) ([]otherPlatform, error) {
	resp, err := env.ASC.Get(ctx, "/v1/apps/"+appID+"/appStoreVersions", url.Values{
		"filter[appVersionState]":  {strings.Join(activeVersionStates, ",")},
		"fields[appStoreVersions]": {"platform,versionString,appVersionState"},
		"limit":                    {"10"},
	})
	if err != nil {
		return nil, fmt.Errorf("list other platforms' versions: %w", err)
	}
	var out []otherPlatform
	for _, v := range resp.Data {
		if p := v.Str("platform"); p != string(platform) {
			out = append(out, otherPlatform{Platform: p, Version: v.Str("versionString"), State: v.Str("appVersionState")})
		}
	}
	return out, nil
}

func releaseStatus(ctx context.Context, env *tool.Env, in statusIn) (*tool.Result, error) {
	app, err := env.Resolve.App(ctx, in.App)
	if err != nil {
		return nil, err
	}
	platform := app.Platform(in.Platform)
	ref := in.Version
	if ref == "" {
		ref = tool.VersionEditable
	}
	s, err := loadStatusSnapshot(ctx, env, app, platform, ref)
	if err != nil {
		return nil, err
	}
	out := statusOut{App: newAppOut(app), Checks: runChecks(s), AppStoreLink: versionURL(app.ID, platform)}
	if in.CheckURLs {
		out.Checks = append(out.Checks, checkURLs(ctx, s))
	}
	out.Version = statusVersion{String: string(ref), Platform: platform}
	if s.Version != nil {
		v := s.Version.Version
		out.Version = statusVersion{ID: v.ID, String: v.Str("versionString"), AppVersionState: v.Str("appVersionState"), Platform: platform, ReleaseType: v.Str("releaseType"), Exists: true}
		if b, ok := s.build(); ok {
			out.Build = &statusBuild{ID: b.ID, Number: b.Str("version"), ProcessingState: b.Str("processingState")}
			out.Build.Expired, _ = b.Bool("expired")
			if v, set := b.Bool("usesNonExemptEncryption"); set {
				out.Build.UsesNonExemptEncryption = &v
			}
		}
		if p, ok := s.Version.one("appStoreVersionPhasedRelease", "appStoreVersionPhasedReleases"); ok {
			out.PhasedState = p.Str("phasedReleaseState")
		}
	}
	if s.Submission != nil {
		out.Submission = map[string]any{"id": s.Submission.ID, "state": s.Submission.Str("state")}
	}
	for _, c := range out.Checks {
		switch c.Status {
		case statusOK:
			out.Summary.OK++
		case statusWarn:
			out.Summary.Warn++
		case statusInfo:
			out.Summary.Info++
		case statusManual:
			out.Summary.Manual++
		default:
			out.Summary.Block++
		}
	}
	out.Summary.Phase = releasePhase(s)
	if out.Summary.Phase == phasePreparing {
		ready := out.Summary.Block == 0
		out.Summary.Ready = &ready
	}
	var otherErr error
	if in.Platform == "" {
		out.PlatformInferred = true
		out.OtherPlatforms, otherErr = otherPlatforms(ctx, env, app.ID, platform)
	}
	res := tool.OK(&out)
	if otherErr != nil {
		res.Warn("other platforms not checked: " + otherErr.Error())
	}
	seen := map[string]bool{}
	for _, o := range out.OtherPlatforms {
		if !seen[o.Platform] {
			seen[o.Platform] = true
			res.Then(tool.NextStep{Tool: "release_status", Args: map[string]any{"app": app.ID, "platform": o.Platform}})
		}
	}
	reviewNext := tool.NextStep{Tool: "release_review_status", Args: map[string]any{"app": app.ID, "platform": string(platform)}}
	if s.Version == nil && !concreteVersion(ref) && s.InFlight != nil {
		f := s.InFlight
		out.InFlight = &statusInFlight{ID: f.ID, String: f.Str("versionString"), AppVersionState: f.Str("appVersionState")}
		if slices.Contains([]string{"WAITING_FOR_REVIEW", "IN_REVIEW"}, out.InFlight.AppVersionState) {
			opt := statusOption{
				Tool: "release_cancel", Args: map[string]any{"app": app.ID, "platform": string(platform)},
				Reason: "only if the user wants to change " + out.InFlight.String + " before review; withdrawing loses its place in the review queue",
			}
			if !env.Profile.AllowWrites {
				opt.Locked = "writes_disabled"
				opt.Unlock = &tool.NextStep{Tool: "toolsets", Args: map[string]any{"action": "enable_writes"}}
			}
			out.InFlight.Options = []statusOption{opt}
		}
		res.Then(reviewNext)
	} else if out.Summary.Phase == phaseInReview {
		res.Then(reviewNext)
	}
	if in.Desired != nil {
		plan, next, err := planRelease(ctx, env, s, in)
		if err != nil {
			return nil, err
		}
		out.Plan = plan
		if c := plan.missingBuild; c != nil {
			out.Checks = append(out.Checks, *c)
			out.Summary.Block++
			if out.Summary.Ready != nil {
				ready := false
				out.Summary.Ready = &ready
			}
			res.Then(tool.NextStep{Tool: c.FixVia.Tool, Args: c.FixVia.Args})
		}
		res.Then(next...)
	}
	for _, c := range out.Checks {
		if (c.Status == statusWarn || c.Status == statusBlock) && c.FixVia != nil && c.FixVia.Tool != "" && in.Desired == nil {
			args := c.FixVia.Args
			if args == nil {
				args = map[string]any{"app": app.ID, "platform": string(platform)}
			}
			res.Then(tool.NextStep{Tool: c.FixVia.Tool, Args: args})
			break
		}
	}
	if shotsNeedWork(out.Checks) && hasPlacements(s.Library) {
		// The version's screenshots live (also) in the Asset Library. The
		// suggestion carries no dir: library_plan needs dir, remove or archive.
		res.Then(tool.NextStep{Tool: "library_plan", Args: map[string]any{"app": app.ID, "platform": string(platform)}}).
			Warn("screenshots are (also) placed from the Asset Library: to fix them call library_plan with dir (a folder of screenshots to upload), remove or archive")
	}
	return res, nil
}

// shotsNeedWork reports a screenshots check that is not ok.
func shotsNeedWork(checks []check) bool {
	return slices.ContainsFunc(checks, func(c check) bool {
		return c.ID == "screenshots" && (c.Status == statusWarn || c.Status == statusBlock)
	})
}

// hasPlacements reports any Asset Library placement.
func hasPlacements(lib map[string][]assetlib.Placement) bool {
	for _, ps := range lib {
		if len(ps) > 0 {
			return true
		}
	}
	return false
}

// releasePhase classifies where the inspected version is in its lifecycle.
func releasePhase(s *statusSnapshot) string {
	if s.Version == nil {
		if !concreteVersion(s.VersionRef) && s.InFlight != nil {
			return phaseFor(s.InFlight.Str("appVersionState"))
		}
		return phaseMissing
	}
	return phaseFor(s.Version.Version.Str("appVersionState"))
}

func phaseFor(state string) string {
	switch {
	case state == "WAITING_FOR_REVIEW" || state == "IN_REVIEW":
		return phaseInReview
	case slices.Contains(lockedStates, state):
		return phasePendingRelease
	case slices.Contains(releasedStates, state):
		return phaseReleased
	default:
		return phasePreparing
	}
}

// loadStatusSnapshot reads everything the preflight needs: 9 GETs plus one
// per version localization (screenshot sets), and the web-session reads
// (App Privacy; the medical device declaration for apps it applies to).
func loadStatusSnapshot(ctx context.Context, env *tool.Env, app tool.App, platform tool.Platform, ref tool.VersionRef) (*statusSnapshot, error) {
	s := &statusSnapshot{App: app, Platform: platform, VersionRef: ref, Now: env.Clock.Now(), Uploadable: pendingUploadable(env.Spec, platform), Screenshots: map[string][]screenshotSet{}, IAPs: map[string]string{}, Subscriptions: map[string]string{}}

	appResp, err := env.ASC.Get(ctx, "/v1/apps/"+app.ID, url.Values{
		"fields[apps]":             {"primaryLocale,contentRightsDeclaration,appStoreVersions"},
		"include":                  {"appStoreVersions"},
		"limit[appStoreVersions]":  {"50"},
		"fields[appStoreVersions]": {"platform,versionString,appVersionState,releaseType"},
	})
	if err != nil {
		return nil, fmt.Errorf("get app: %w", err)
	}
	s.AppAttrs, _ = appResp.First()
	for _, v := range appResp.Included {
		if v.Type != "appStoreVersions" || v.Str("platform") != string(platform) {
			continue
		}
		st := v.Str("appVersionState")
		if slices.Contains(releasedStates, st) {
			s.PriorReleased = true
		}
		if slices.Contains(lockedStates, st) && (s.InFlight == nil || newerVersion(v.Str("versionString"), s.InFlight.Str("versionString"))) {
			s.InFlight = &v
		}
	}

	if ver, err := env.Resolve.Version(ctx, app.ID, platform, ref); err == nil {
		if s.Version, err = fetchVersionDetail(ctx, env, ver.ID); err != nil {
			return nil, err
		}
		if b, ok := s.build(); ok {
			if s.BuildVersion, err = buildMarketingVersion(ctx, env, b.ID); err != nil {
				return nil, err
			}
		}
	} else if !tool.IsNotFound(err) {
		return nil, err
	}

	if err := loadAppInfo(ctx, env, s); err != nil {
		return nil, err
	}
	if s.Version != nil {
		for _, l := range s.Version.localizations() {
			sets, err := fetchScreenshotSets(ctx, env, l.ID)
			if err != nil {
				return nil, err
			}
			s.Screenshots[l.Str("locale")] = sets
		}
		loadLibrary(ctx, env, s)
		loadBuildDevices(ctx, env, s)
		loadReviewAttachments(ctx, env, s)
	}
	if s.PriceSet, err = exists(ctx, env, "/v1/apps/"+app.ID+"/appPriceSchedule", url.Values{"include": {"baseTerritory"}}); err != nil {
		return nil, err
	}
	loadAvailability(ctx, env, s)
	if sub, ok, err := fetchOpenSubmission(ctx, env, app.ID, platform); err != nil {
		return nil, err
	} else if ok {
		s.Submission = &sub
	}
	fetchAccessibility(ctx, env, s)
	fetchCPPKeywords(ctx, env, s)
	fetchPrivacy(ctx, env, s)
	fetchMedicalDevice(ctx, env, s)
	if err := loadProducts(ctx, env, s); err != nil {
		return nil, err
	}
	return s, nil
}

// releasedStates mark a version that reached the store.
var releasedStates = []string{"READY_FOR_DISTRIBUTION", "REPLACED_WITH_NEW_VERSION", "DEVELOPER_REMOVED_FROM_SALE", "REMOVED_FROM_SALE"}

func loadAppInfo(ctx context.Context, env *tool.Env, s *statusSnapshot) error {
	resp, err := env.ASC.Get(ctx, "/v1/apps/"+s.App.ID+"/appInfos", url.Values{
		"include":                     {"appInfoLocalizations,ageRatingDeclaration,primaryCategory,secondaryCategory"},
		"limit[appInfoLocalizations]": {"50"},
	})
	if err != nil {
		return fmt.Errorf("list app infos: %w", err)
	}
	if len(resp.Data) == 0 {
		return nil
	}
	info := resp.Data[0]
pickInfo:
	for _, i := range resp.Data {
		// Match the app-info states accepted by metadata's appinfo_update.
		switch i.Str("state") {
		case "PREPARE_FOR_SUBMISSION", "DEVELOPER_REJECTED", "REJECTED", "READY_FOR_REVIEW":
			s.AppInfoEditable, info = true, i
			break pickInfo
		case "REPLACED_WITH_NEW_INFO":
			continue
		case "READY_FOR_DISTRIBUTION":
			if info.Str("state") == "REPLACED_WITH_NEW_INFO" {
				info = i
			}
		default:
			info = i // locked, but more recent than the live info
		}
	}
	for _, i := range resp.Data {
		if i.Str("state") == "READY_FOR_DISTRIBUTION" && i.ID != info.ID {
			s.LiveAgeTier = i.Str("appStoreAgeRating")
		}
	}
	s.AgeTier = info.Str("appStoreAgeRating")
	for _, rel := range []string{"primaryCategory", "secondaryCategory"} {
		if id := info.RelID(rel); id != "" {
			s.Categories = append(s.Categories, id)
		}
	}
	locIDs := info.RelIDs("appInfoLocalizations")
	ageID := info.RelID("ageRatingDeclaration")
	for _, r := range resp.Included {
		switch {
		case r.Type == "appInfoLocalizations" && slices.Contains(locIDs, r.ID):
			s.AppInfoLocs = append(s.AppInfoLocs, r)
		case r.Type == "ageRatingDeclarations" && r.ID == ageID:
			s.AgeRating = &r
		}
	}
	slices.SortFunc(s.AppInfoLocs, func(a, b tool.Resource) int { return strings.Compare(a.Str("locale"), b.Str("locale")) })
	return nil
}

func fetchScreenshotSets(ctx context.Context, env *tool.Env, locID string) ([]screenshotSet, error) {
	resp, err := env.ASC.Get(ctx, "/v1/appStoreVersionLocalizations/"+locID+"/appScreenshotSets", url.Values{
		"include":                {"appScreenshots"},
		"fields[appScreenshots]": {"assetDeliveryState"},
		"limit[appScreenshots]":  {"10"},
		"limit":                  {"50"},
	})
	if err != nil {
		return nil, fmt.Errorf("list screenshot sets: %w", err)
	}
	shots := map[string]string{}
	for _, r := range resp.Included {
		if r.Type == "appScreenshots" {
			st, _ := tool.Unwrap(r.Attributes["assetDeliveryState"]).(map[string]any)
			state, _ := st["state"].(string)
			shots[r.ID] = state
		}
	}
	var out []screenshotSet
	for _, set := range resp.Data {
		ss := screenshotSet{Display: applemeta.DisplayType(set.Str("screenshotDisplayType"))}
		for _, id := range set.RelIDs("appScreenshots") {
			ss.States, ss.IDs = append(ss.States, shots[id]), append(ss.IDs, id)
		}
		out = append(out, ss)
	}
	return out, nil
}

// loadLibrary reads the Asset Library placements of the version's
// localizations that have any (one discovery request, then one per placed
// localization); a failure leaves the screenshots verdict as before and is
// reported as an item.
func loadLibrary(ctx context.Context, env *tool.Env, s *statusSnapshot) {
	locs := s.Version.localizations()
	ids, err := assetlib.Placed(ctx, env, s.Version.Version.ID)
	if err != nil {
		s.LibraryErr = libraryErr(err)
		return
	}
	lib, err := assetlib.ForLocalizations(ctx, env, ids)
	if err != nil {
		s.LibraryErr = libraryErr(err)
		return
	}
	s.Library = map[string][]assetlib.Placement{}
	for _, l := range locs {
		s.Library[l.Str("locale")] = lib.ByLocalization[l.ID]
	}
}

// loadBuildDevices reads which device kinds the attached iOS build's App
// bundle ships to: the device models App Store thinning lists for it
// (buildBundleFileSizes; live 2026-10-26: iPhone*, iPad*, Watch* and
// "Universal"). Extensions are not listed as bundles. Any failure leaves
// Devices nil, i.e. unknown.
func loadBuildDevices(ctx context.Context, env *tool.Env, s *statusSnapshot) {
	if s.Platform != tool.IOS {
		return
	}
	b, ok := s.Version.one("build", "builds")
	if !ok {
		return
	}
	resp, err := env.ASC.Get(ctx, "/v1/builds/"+b.ID, url.Values{
		"include": {"buildBundles"}, "fields[builds]": {"buildBundles"},
		"fields[buildBundles]": {"bundleType"}, "limit[buildBundles]": {"50"},
	})
	if err != nil {
		return
	}
	bundle := ""
	for _, r := range resp.Included {
		if r.Type == "buildBundles" && r.Str("bundleType") == "APP" {
			bundle = r.ID
			break
		}
	}
	if bundle == "" {
		return
	}
	sizes, err := env.ASC.List(ctx, "/v1/buildBundles/"+bundle+"/buildBundleFileSizes", tool.ListOptions{
		Fields: map[string][]string{"buildBundleFileSizes": {"deviceModel"}}, MaxItems: 1000,
	})
	if err != nil {
		return
	}
	d := &buildDevices{}
	for _, r := range sizes.Data {
		switch m := r.Str("deviceModel"); { // trusted: Apple device identifier, prefix-matched, never echoed
		case strings.HasPrefix(m, "iPhone"), strings.HasPrefix(m, "iPod"):
			d.IPhone = true
		case strings.HasPrefix(m, "iPad"):
			d.IPad = true
		case strings.HasPrefix(m, "Watch"):
			d.Watch = true
		}
	}
	if d.IPhone || d.IPad || d.Watch {
		s.Devices = d
	}
}

func libraryErr(err error) string {
	if st := tool.APIStatus(err); st != 0 {
		return fmt.Sprintf("HTTP %d", st)
	}
	return "request failed"
}

// loadReviewAttachments reads the App Review attachment file names.
func loadReviewAttachments(ctx context.Context, env *tool.Env, s *statusSnapshot) {
	d, ok := s.Version.one("appStoreReviewDetail", "appStoreReviewDetails")
	if !ok {
		return
	}
	resp, err := env.ASC.List(ctx, "/v1/appStoreReviewDetails/"+d.ID+"/appStoreReviewAttachments", tool.ListOptions{
		Fields: map[string][]string{"appStoreReviewAttachments": {"fileName"}}, Limit: 50, MaxItems: 50,
	})
	if err != nil {
		s.AttachmentsErr = libraryErr(err)
		return
	}
	for _, r := range resp.Data {
		s.ReviewAttachments = append(s.ReviewAttachments, r.Str("fileName"))
	}
}

// exists GETs path and reports false on 404.
func exists(ctx context.Context, env *tool.Env, path string, q url.Values) (bool, error) {
	_, err := env.ASC.Get(ctx, path, q)
	switch {
	case err == nil:
		return true, nil
	case tool.IsNotFound(err):
		return false, nil
	default:
		return false, fmt.Errorf("get %s: %w", path, err)
	}
}

// availabilityID returns the app's appAvailabilities (v2) id, "" when none.
func availabilityID(ctx context.Context, env *tool.Env, appID string) (string, error) {
	resp, err := env.ASC.Get(ctx, "/v1/apps/"+appID+"/appAvailabilityV2", nil)
	switch {
	case err == nil:
		if r, ok := resp.First(); ok {
			return r.ID, nil
		}
		return "", nil
	case tool.IsNotFound(err):
		return "", nil
	default:
		return "", fmt.Errorf("get app availability: %w", err)
	}
}

// loadAvailability shares one territory list between the China compliance
// advisory and the Korea-only age-rating questions.
func loadAvailability(ctx context.Context, env *tool.Env, s *statusSnapshot) {
	id, err := availabilityID(ctx, env, s.App.ID)
	if err != nil {
		s.AvailabilityErr = "app availability: " + libraryErr(err)
		return
	}
	s.AvailabilitySet = id != ""
	if !s.AvailabilitySet {
		return
	}
	res, err := env.ASC.List(ctx, "/v2/appAvailabilities/"+id+"/territoryAvailabilities", tool.ListOptions{
		Include:  []string{"territory"},
		Fields:   map[string][]string{"territoryAvailabilities": {"available", "territory"}},
		Limit:    200,
		MaxItems: 500,
	})
	if err != nil {
		s.AvailabilityErr = "territory availability: " + libraryErr(err)
		return
	}
	var china, korea *tool.Resource
	complete := res.NextCursor == ""
	for i := range res.Data {
		r := &res.Data[i]
		switch r.RelID("territory") {
		case "":
			complete = false
		case "CHN":
			china = r
		case "KOR":
			korea = r
		}
	}
	s.ChinaAvailable = storefrontAvailable(china, complete)
	s.KoreaAvailable = storefrontAvailable(korea, complete)
}

// An absent storefront is unavailable only if the list was complete.
func storefrontAvailable(r *tool.Resource, complete bool) *bool {
	if r == nil {
		if complete {
			return new(bool)
		}
	} else if v, ok := r.Bool("available"); ok {
		return &v
	}
	return nil
}

// newerVersion reports a > b for dotted numeric version strings.
func newerVersion(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(as), len(bs)) {
		var x, y int
		if i < len(as) {
			x, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			y, _ = strconv.Atoi(bs[i])
		}
		if x != y {
			return x > y
		}
	}
	return false
}

func loadProducts(ctx context.Context, env *tool.Env, s *statusSnapshot) error {
	iaps, err := env.ASC.List(ctx, "/v1/apps/"+s.App.ID+"/inAppPurchasesV2", tool.ListOptions{Include: []string{"versions"}, Query: url.Values{"limit[versions]": {"5"}}, MaxItems: productsMax})
	if err != nil {
		return fmt.Errorf("list in-app purchases: %w", err)
	}
	if iaps.NextCursor != "" {
		s.ProductsTruncated = append(s.ProductsTruncated, fmt.Sprintf("in-app purchase list truncated at %d; first-time product check is partial", len(iaps.Data)))
	}
	versionState := map[string]string{}
	for _, r := range iaps.Included {
		if r.Type == "inAppPurchaseVersions" {
			versionState[r.ID] = r.Str("state")
		}
	}
	for _, p := range iaps.Data {
		name := p.Str("name") // trusted: team-created product label used as a map key and check item
		if name == "" {
			name = p.Str("productId")
		}
		var states []string
		for _, id := range p.RelIDs("versions") {
			states = append(states, versionState[id])
		}
		st := ""
		switch {
		case slices.Contains(states, "READY_FOR_REVIEW"):
			st = "READY_FOR_REVIEW"
		case slices.Contains(states, "PREPARE_FOR_SUBMISSION") && p.Str("state") != "APPROVED":
			st = "PREPARE_FOR_SUBMISSION"
		case slices.Contains(states, "REJECTED"):
			st = "REJECTED"
		case slices.Contains(states, "DEVELOPER_REJECTED"):
			st = "DEVELOPER_REJECTED"
		case len(states) == 0:
			st = p.Str("state")
		}
		if st == "" {
			continue
		}
		s.IAPs[name] = st
		if slices.Contains(iapReady, st) {
			s.ReadyIAPs = append(s.ReadyIAPs, productLabel(p))
		}
	}
	groups, err := env.ASC.List(ctx, "/v1/apps/"+s.App.ID+"/subscriptionGroups", tool.ListOptions{Include: []string{"subscriptions"}, Query: url.Values{"limit[subscriptions]": {"50"}}, MaxItems: productsMax})
	if err != nil {
		return fmt.Errorf("list subscription groups: %w", err)
	}
	if groups.NextCursor != "" {
		s.ProductsTruncated = append(s.ProductsTruncated, fmt.Sprintf("subscription group list truncated at %d; first-time product check is partial", len(groups.Data)))
	}
	for _, r := range groups.Included {
		if r.Type == "subscriptions" {
			name := r.Str("name") // trusted: team-created product label used as a map key and check item
			if name == "" {
				name = r.Str("productId")
			}
			s.Subscriptions[name] = r.Str("state")
			if slices.Contains(subReady, r.Str("state")) {
				s.ReadySubscriptions = append(s.ReadySubscriptions, productLabel(r))
			}
		}
	}
	return nil
}

// planRelease computes what release_prepare would change and proposes the
// release_prepare (and optionally release_submit) plans.
func planRelease(ctx context.Context, env *tool.Env, s *statusSnapshot, in statusIn) (*statusPlan, []tool.NextStep, error) {
	d := *in.Desired
	plan := &statusPlan{Changes: []string{}}
	versionString := string(s.VersionRef)
	if s.Version != nil {
		versionString = s.Version.Version.Str("versionString")
	} else if !concreteVersion(s.VersionRef) {
		plan.Notes = append(plan.Notes, "no editable version: pass version (e.g. \"1.4\") to plan its creation")
		return plan, nil, nil
	}
	wn, err := normalizeWhatsNew(d.WhatsNew)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", tool.ErrInvalidArgs, err)
	}
	rt := strings.ToUpper(d.ReleaseType)
	if rt == releaseScheduled && d.EarliestReleaseDate == "" {
		return nil, nil, fmt.Errorf("%w: release_type SCHEDULED needs earliest_release_date", tool.ErrInvalidArgs)
	}

	var cur tool.Resource
	if s.Version == nil {
		plan.Changes = append(plan.Changes, fmt.Sprintf("create %s version %s", s.Platform, versionString))
	} else {
		cur = s.Version.Version
	}

	// Build.
	buildID, curBuildID := "", ""
	var target *tool.Resource
	if s.Version != nil {
		if b, ok := s.build(); ok {
			curBuildID, target = b.ID, &b
		}
	}
	if d.Build != "" {
		b, err := env.Resolve.Build(ctx, s.App.ID, s.Platform, versionedBuildRef(d.Build, versionString))
		var nf *tool.ErrNotFound
		switch {
		case errors.As(err, &nf):
			// The report stays useful on release day: the missing build is a
			// blocker, and the plan goes on without the build step.
			plan.missingBuild = &check{
				ID: "desired_build", Status: statusBlock, Detail: nf.Hint,
				FixVia: &fixVia{Tool: "builds_wait", Args: map[string]any{"app": s.App.ID, "platform": string(s.Platform), "build": string(d.Build)}},
			}
			d.Build = ""
		case err != nil:
			return nil, nil, err
		default:
			buildID = b.ID
			if b.ID != curBuildID {
				plan.Changes = append(plan.Changes, fmt.Sprintf("attach build %s (%s)", b.Number, b.ID))
				target = nil
				if b.ProcessingState != "VALID" {
					plan.Notes = append(plan.Notes, "build "+b.Number+" is "+b.ProcessingState+"; wait with builds_wait before submitting")
				}
			}
		}
	}

	// What's New: existing locales only.
	intendedWN := map[string]string{}
	if len(wn) > 0 {
		existing := map[string]string{}
		if s.Version != nil {
			for _, l := range s.Version.localizations() {
				existing[l.Str("locale")] = l.Str("whatsNew") // trusted: comparison input for the plan
			}
		}
		switch {
		case !s.PriorReleased:
			plan.Notes = append(plan.Notes, "first version: What's New is skipped (Apple rejects it on a first release)")
		case s.Version == nil:
			// The new version's locales are copied from the previous one;
			// release_prepare sets What's New on them in the same call.
			for _, loc := range slices.Sorted(maps.Keys(wn)) {
				if err := applemeta.Check(applemeta.FieldWhatsNew, wn[loc]); err != nil {
					return nil, nil, fmt.Errorf("%w: whats_new %s: %v", tool.ErrInvalidArgs, loc, err)
				}
				if loc == "*" {
					plan.Changes = append(plan.Changes, "set What's New for every locale of the new version")
					continue
				}
				plan.Changes = append(plan.Changes, "set What's New for "+loc+" (if the new version has it)")
			}
		default:
			if all, ok := wn["*"]; ok {
				for loc := range existing {
					intendedWN[loc] = all
				}
			}
			for loc, text := range wn {
				if loc == "*" {
					continue
				}
				if _, ok := existing[loc]; !ok {
					plan.SkippedLocales = append(plan.SkippedLocales, loc)
					continue
				}
				intendedWN[loc] = text
			}
			for loc, text := range intendedWN {
				if err := applemeta.Check(applemeta.FieldWhatsNew, text); err != nil {
					return nil, nil, fmt.Errorf("%w: whats_new %s: %v", tool.ErrInvalidArgs, loc, err)
				}
				if existing[loc] == text {
					delete(intendedWN, loc)
				}
			}
			for _, loc := range slices.Sorted(maps.Keys(intendedWN)) {
				plan.Changes = append(plan.Changes, "set What's New for "+loc)
			}
			slices.Sort(plan.SkippedLocales)
			if len(plan.SkippedLocales) > 0 {
				plan.Notes = append(plan.Notes, "skipped_locales do not exist on the version; add them with metadata_plan (they need a description and keywords)")
			}
		}
	}

	// Release type.
	if rt != "" && (rt != cur.Str("releaseType") || d.EarliestReleaseDate != cur.Str("earliestReleaseDate")) {
		plan.Changes = append(plan.Changes, strings.TrimSpace("set release type "+rt+" "+d.EarliestReleaseDate))
	} else if rt == "" && s.Version != nil {
		plan.Notes = append(plan.Notes, "release type stays "+cur.Str("releaseType"))
	}

	// Phased release.
	if d.Phased != nil {
		hasPhased := false
		if s.Version != nil {
			_, hasPhased = s.Version.one("appStoreVersionPhasedRelease", "appStoreVersionPhasedReleases")
		}
		switch {
		case *d.Phased && !hasPhased && !s.PriorReleased:
			plan.Notes = append(plan.Notes, "phased release is only available for updates; skipped for a first version")
		case *d.Phased && !hasPhased:
			plan.Changes = append(plan.Changes, "enable phased release (starts INACTIVE, begins on release)")
		case !*d.Phased && hasPhased:
			plan.Notes = append(plan.Notes, "phased release already configured; remove it with release_phased")
		}
	}

	// Export compliance.
	if d.UsesNonExemptEncryption != nil {
		switch {
		case target == nil && buildID == "":
			plan.Notes = append(plan.Notes, "no build to set export compliance on")
		case target == nil:
			plan.Changes = append(plan.Changes, fmt.Sprintf("answer export compliance on the attached build (usesNonExemptEncryption=%t) if unanswered", *d.UsesNonExemptEncryption))
		default:
			if v, set := target.Bool("usesNonExemptEncryption"); !set {
				plan.Changes = append(plan.Changes, fmt.Sprintf("set usesNonExemptEncryption=%t on build %s", *d.UsesNonExemptEncryption, target.Str("version")))
			} else if v != *d.UsesNonExemptEncryption {
				plan.Notes = append(plan.Notes, fmt.Sprintf("build already declares usesNonExemptEncryption=%t (from Info.plist); upload a new build to change it", v))
			}
		}
	}

	subState := ""
	if s.Submission != nil {
		subState = s.Submission.Str("state")
	}
	current := stateFromVersion(versionString, s.Platform, s.Version, subState)
	args := nextArgs(s.App, s.Platform, versionString, d)
	var next []tool.NextStep

	if len(plan.Changes) > 0 {
		key, err := prepareArgsKey(s.App, s.Platform, versionString, buildID, d)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", tool.ErrInvalidArgs, err)
		}
		fp, err := current.fingerprint()
		if err != nil {
			return nil, nil, err
		}
		id, err := env.Plans.Propose(ctx, "release_prepare", key, fp, tool.PlanPreview{
			Summary:  fmt.Sprintf("prepare %s %s %s", s.App.Name, s.Platform, versionString),
			Current:  current,
			Intended: plan.Changes,
			Affected: []string{s.App.ID},
		})
		if err != nil {
			return nil, nil, fmt.Errorf("propose release_prepare: %w", err)
		}
		plan.PreparePlanID = id
		a := maps.Clone(args)
		a["plan_id"] = id
		next = append(next, tool.NextStep{Tool: "release_prepare", Args: a})
	} else {
		plan.Notes = append(plan.Notes, "nothing to prepare")
	}

	if d.Submit {
		products := readyProducts(s)
		fp, err := submitFingerprint(intendedState(current, buildID, intendedWN), products)
		if err != nil {
			return nil, nil, err
		}
		preview := tool.PlanPreview{
			Summary:      fmt.Sprintf("submit %s %s %s for App Review", s.App.Name, s.Platform, versionString),
			Affected:     []string{s.App.ID},
			Irreversible: []string{"App Review starts; the version is locked until review ends or the submission is cancelled"},
		}
		if len(products) > 0 {
			preview.Intended = append([]string{"submit the version"}, products...)
		}
		id, err := env.Plans.Propose(ctx, "release_submit", submitArgsKey(s.App, s.Platform, versionString), fp, preview)
		if err != nil {
			return nil, nil, fmt.Errorf("propose release_submit: %w", err)
		}
		plan.SubmitPlanID = id
		next = append(next, tool.NextStep{Tool: "release_submit", Args: map[string]any{
			"app": s.App.ID, "platform": string(s.Platform), "version": versionString, "plan_id": id,
		}})
		plan.Notes = append(plan.Notes, "run release_prepare first; release_submit's plan assumes its changes, and fix every block check before submitting")
	}
	return plan, next, nil
}

// nextArgs renders the release_prepare arguments matching desired.
func nextArgs(app tool.App, platform tool.Platform, version string, d releaseDesired) map[string]any {
	a := map[string]any{"app": app.ID, "platform": string(platform), "version": version}
	if d.Build != "" {
		a["build"] = string(d.Build)
	}
	if len(d.WhatsNew) > 0 {
		a["whats_new"] = d.WhatsNew
	}
	if d.ReleaseType != "" {
		a["release_type"] = strings.ToUpper(d.ReleaseType)
	}
	if d.EarliestReleaseDate != "" {
		a["earliest_release_date"] = d.EarliestReleaseDate
	}
	if d.Phased != nil {
		a["phased"] = *d.Phased
	}
	if d.UsesNonExemptEncryption != nil {
		a["uses_non_exempt_encryption"] = *d.UsesNonExemptEncryption
	}
	return a
}
