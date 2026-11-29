package release

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/idoo/app-store-connect-mcp/internal/applemeta"
	"github.com/idoo/app-store-connect-mcp/internal/tool"
	"github.com/idoo/app-store-connect-mcp/internal/tools/assetlib"
)

// Check statuses.
const (
	statusOK    = "ok"
	statusWarn  = "warn"
	statusBlock = "block"
	// statusInfo is a fact, not a problem: nothing to fix now.
	statusInfo = "info"
	// statusManual is a check app-store-connect-mcp cannot read via the API; a human must
	// confirm it in App Store Connect (fix_via.manual is the deep link).
	statusManual = "manual"
)

// lockedStates are AppVersionState values of a submitted-but-unreleased
// version: its build and metadata cannot change.
var lockedStates = []string{"WAITING_FOR_REVIEW", "IN_REVIEW", "ACCEPTED", "PENDING_DEVELOPER_RELEASE", "PENDING_APPLE_RELEASE", "PROCESSING_FOR_DISTRIBUTION"}

// versionScopedChecks cannot change while the version is with App Review.
var versionScopedChecks = []string{"build", "export_compliance", "whats_new", "listing", "screenshots", "review_detail", "iphone_duo_screenshots", "cpp_keywords"}

// fixVia says how a check is fixed: a app-store-connect-mcp tool, or manually at a URL.
type fixVia struct {
	Tool   string         `json:"tool,omitempty"`
	Args   map[string]any `json:"args,omitempty"`
	Manual string         `json:"manual,omitempty"`
}

// check is one preflight result.
type check struct {
	ID          string   `json:"id"`
	Status      string   `json:"status"`
	Detail      string   `json:"detail"`
	Items       []string `json:"items,omitempty"`
	NonBlocking []string `json:"non_blocking,omitempty"`
	// Untrusted is third-party text (e.g. attachment file names).
	Untrusted []tool.Untrusted `json:"untrusted,omitempty"`
	FixVia    *fixVia          `json:"fix_via,omitempty"`
}

// screenshotSet is one display slot of a localization.
type screenshotSet struct {
	Display applemeta.DisplayType
	States  []string // assetDeliveryState.state per screenshot
	IDs     []string // appScreenshot ids, parallel to States
}

// statusSnapshot is everything the preflight reads.
type statusSnapshot struct {
	App      tool.App
	Platform tool.Platform
	// AppAttrs are the app attributes (contentRightsDeclaration, primaryLocale).
	AppAttrs tool.Resource
	// PriorReleased reports a previous version reached the store (What's New
	// is required only then).
	PriorReleased bool
	// Version is nil when the requested version does not exist.
	Version *versionDetail
	// Devices is what the attached iOS build ships to; nil when unknown.
	Devices    *buildDevices
	VersionRef tool.VersionRef
	// InFlight is the newest locked (submitted, unreleased) version of the
	// platform, from the app's included versions; nil when none.
	InFlight *tool.Resource
	// Regional availability; nil when unknown. Both use the same public list.
	KoreaAvailable, ChinaAvailable *bool
	// AvailabilityErr distinguishes an unreadable availability from a missing one.
	AvailabilityErr string
	// AppInfoEditable means appinfo_update accepts age-rating changes.
	AppInfoEditable bool
	// AppInfoLocs are the editable appInfo localizations (name, subtitle, privacy URL).
	AppInfoLocs []tool.Resource
	AgeRating   *tool.Resource
	// AgeTier / LiveAgeTier are appStoreAgeRating of the editable and the
	// live appInfo ("" when unknown).
	AgeTier, LiveAgeTier string
	// A11y are the app's accessibilityDeclarations; A11yErr is set when
	// they could not be read.
	A11y    []tool.Resource
	A11yErr string
	// Screenshots maps locale to its screenshot sets.
	Screenshots map[string][]screenshotSet
	// Library maps locale to its Asset Library placements; LibraryErr is
	// set when the library could not be read.
	Library    map[string][]assetlib.Placement
	LibraryErr string
	// ReviewAttachments are the App Review attachment file names;
	// AttachmentsErr is set when they could not be read.
	ReviewAttachments []string
	AttachmentsErr    string
	// PriceSet / AvailabilitySet report whether a schedule/availability exists.
	PriceSet, AvailabilitySet bool
	Submission                *tool.Resource
	// BuildVersion is the marketing version (preReleaseVersion.version) of
	// the attached build; "" when unknown.
	BuildVersion string
	// IAPs: product name → version state (or product state when unversioned).
	IAPs map[string]string
	// Subscriptions: product name → state.
	Subscriptions map[string]string
	// ReadyIAPs / ReadySubscriptions are the product ids checkProducts lists
	// as ready; release_submit attaches them unless told not to.
	ReadyIAPs, ReadySubscriptions []string
	// ProductsTruncated describes product lists cut at the item cap.
	ProductsTruncated []string
	// Now is when the snapshot was read (date-dependent checks).
	Now time.Time
	// Uploadable reports per pending display type whether the pinned spec
	// can upload it.
	Uploadable map[applemeta.DisplayType]bool
	// CPPs are the custom product page localizations with their search
	// keywords; CPPErr is set when they could not be read.
	CPPs   []cppLocale
	CPPErr string
	// PrivacyPublished is the App Privacy publish state read through the
	// web session; nil when unknown (PrivacyErr says why).
	PrivacyPublished *bool
	PrivacyErr       error
	// Categories are the editable appInfo's primary and secondary category ids.
	Categories []string
	// MedicalDevice is the regulated medical device requirement read through
	// the web session, only for apps it applies to; nil when not read
	// (MedicalDeviceErr says why).
	MedicalDevice    *tool.MedicalDeviceRequirement
	MedicalDeviceErr error
}

func fixTool(name string) *fixVia { return &fixVia{Tool: name} }
func fixURL(u string) *fixVia     { return &fixVia{Manual: u} }

// runChecks evaluates every preflight check (pure).
func runChecks(s *statusSnapshot) []check {
	var out []check
	out = append(out, checkVersion(s))
	if s.Version != nil {
		out = append(out, checkBuild(s), checkExportCompliance(s), checkWhatsNew(s), checkListing(s), checkScreenshots(s), checkReviewDetail(s))
		if s.Platform == tool.IOS {
			out = append(out, checkPendingDisplays(s), checkCPPKeywords(s))
		}
	}
	out = append(out, checkAgeRating(s), checkAccessibility(s), checkContentRights(s), checkPricing(s), checkChinaCompliance(s), checkProducts(s), checkPrivacy(s))
	if c, ok := checkMedicalDevice(s); ok {
		out = append(out, c)
	}
	out = append(out, checkSubmission(s))
	if s.Version != nil {
		out = append(out, checkPhased(s))
	}
	if st := s.lockedState(); st != "" {
		relabel(out, "locked while "+st+": ")
	} else if st := s.releasedState(); st != "" {
		relabel(out, "informational, "+st+" version is not editable: ")
	}
	return out
}

// relabel turns the version-scoped problems of a non-editable version into
// info, keeping their items (e.g. the missing screenshot slots per locale).
func relabel(out []check, prefix string) {
	for i, c := range out {
		if slices.Contains(versionScopedChecks, c.ID) && (c.Status == statusWarn || c.Status == statusBlock) {
			out[i].Status, out[i].FixVia = statusInfo, nil
			out[i].Detail = prefix + c.Detail
		}
	}
}

// releasedState returns the state of the inspected version when it already
// reached the store, else "".
func (s *statusSnapshot) releasedState() string {
	if s.Version == nil {
		return ""
	}
	if st := s.Version.Version.Str("appVersionState"); slices.Contains(releasedStates, st) {
		return st
	}
	return ""
}

// lockedState returns the state of the inspected version when it is
// submitted but unreleased, else "".
func (s *statusSnapshot) lockedState() string {
	if s.Version == nil {
		return ""
	}
	if st := s.Version.Version.Str("appVersionState"); slices.Contains(lockedStates, st) {
		return st
	}
	return ""
}

// prepareVersionFix keeps a requested new version in the follow-up call;
// never suggest creating an existing version or one named "editable".
func prepareVersionFix(s *statusSnapshot) *fixVia {
	fix := fixTool("release_prepare")
	if s.Version == nil && concreteVersion(s.VersionRef) {
		fix.Args = map[string]any{"app": s.App.ID, "platform": string(s.Platform), "version": string(s.VersionRef)}
	}
	return fix
}

func checkVersion(s *statusSnapshot) check {
	c := check{ID: "version"}
	if s.Version == nil {
		switch {
		case concreteVersion(s.VersionRef):
			c.Status, c.FixVia = statusBlock, prepareVersionFix(s)
			c.Detail = fmt.Sprintf("version %s does not exist for %s", s.VersionRef, s.Platform)
		case s.InFlight != nil:
			c.Status = statusInfo
			c.Detail = fmt.Sprintf("no editable %s version: %s is %s (in flight); release_review_status tracks it", s.Platform, s.InFlight.Str("versionString"), s.InFlight.Str("appVersionState"))
		default:
			c.Status, c.FixVia = statusBlock, fixTool("release_prepare")
			c.Detail = fmt.Sprintf("no %s version in preparation or in flight; release_prepare with a version string creates one", s.Platform)
		}
		return c
	}
	state := s.Version.Version.Str("appVersionState")
	c.Detail = fmt.Sprintf("%s %s is %s", s.Platform, s.Version.Version.Str("versionString"), state)
	switch state {
	case "WAITING_FOR_REVIEW", "IN_REVIEW":
		c.Status = statusInfo
		c.Detail += "; submitted, waiting for Apple (release_review_status tracks it)"
	case "PENDING_DEVELOPER_RELEASE":
		c.Status, c.FixVia = statusOK, fixTool("release_publish")
		c.Detail += "; approved, waiting for release_publish"
	case "ACCEPTED", "PENDING_APPLE_RELEASE", "PROCESSING_FOR_DISTRIBUTION":
		c.Status = statusInfo
		c.Detail += "; approved, Apple is releasing it"
	case "READY_FOR_DISTRIBUTION", "REPLACED_WITH_NEW_VERSION", "DEVELOPER_REMOVED_FROM_SALE", "REMOVED_FROM_SALE":
		c.Status = statusWarn
		c.Detail += "; already released, create a new version to ship changes"
	default:
		c.Status = statusOK
	}
	return c
}

func (s *statusSnapshot) build() (tool.Resource, bool) {
	return s.Version.one("build", "builds")
}

func checkBuild(s *statusSnapshot) check {
	c := check{ID: "build"}
	b, ok := s.build()
	switch {
	case !ok:
		c.Status, c.Detail, c.FixVia = statusBlock, "no build attached", fixTool("release_prepare")
	case b.Str("processingState") == "PROCESSING":
		c.Status, c.Detail, c.FixVia = statusWarn, "build "+b.Str("version")+" is still processing", fixTool("builds_wait")
	case b.Str("processingState") != "VALID":
		c.Status, c.Detail, c.FixVia = statusBlock, "build "+b.Str("version")+" is "+b.Str("processingState"), fixTool("release_prepare")
	default:
		if exp, _ := b.Bool("expired"); exp {
			c.Status, c.Detail, c.FixVia = statusBlock, "build "+b.Str("version")+" is expired", fixTool("release_prepare")
			break
		}
		want := s.Version.Version.Str("versionString")
		if s.BuildVersion != "" && want != "" && !tool.SameMarketingVersion(s.BuildVersion, want) {
			c.Status, c.FixVia = statusBlock, fixTool("release_prepare")
			c.Detail = fmt.Sprintf("build %s belongs to version %s, not %s; attach a %s build (build: \"latest\" picks the newest one)", b.Str("version"), s.BuildVersion, want, want)
			break
		}
		c.Status, c.Detail = statusOK, "build "+b.Str("version")+" attached and VALID"
	}
	return c
}

func checkExportCompliance(s *statusSnapshot) check {
	c := check{ID: "export_compliance"}
	b, ok := s.build()
	if !ok {
		c.Status, c.Detail, c.FixVia = statusBlock, "no build to answer export compliance for", fixTool("release_prepare")
		return c
	}
	v, set := b.Bool("usesNonExemptEncryption")
	switch {
	case !set || s.Version.Version.Str("appVersionState") == "WAITING_FOR_EXPORT_COMPLIANCE":
		c.Status, c.Detail, c.FixVia = statusBlock, "export compliance unanswered (usesNonExemptEncryption is null)", fixTool("release_prepare")
	case v:
		c.Status, c.Detail = statusWarn, "build uses non-exempt encryption; an approved encryption declaration must be linked"
		c.FixVia = fixURL(ascURL(s.App.ID, "distribution/info"))
	default:
		c.Status, c.Detail = statusOK, "exempt encryption declared"
	}
	return c
}

func checkWhatsNew(s *statusSnapshot) check {
	c := check{ID: "whats_new", Status: statusOK}
	if !s.PriorReleased {
		c.Detail = "first version: What's New is not required (and cannot be set)"
		return c
	}
	for _, l := range s.Version.localizations() {
		if strings.TrimSpace(l.Str("whatsNew")) == "" { // trusted: emptiness check
			c.Items = append(c.Items, l.Str("locale"))
		}
	}
	if len(c.Items) > 0 {
		c.Status, c.FixVia = statusBlock, fixTool("release_prepare")
		c.Detail = fmt.Sprintf("What's New missing in %d locale(s)", len(c.Items))
	} else {
		c.Detail = "What's New set in every locale"
	}
	return c
}

func limitIssue(locale string, f applemeta.Field, v string) string {
	if err := applemeta.Check(f, v); err != nil {
		return locale + ": " + err.Error()
	}
	return ""
}

func checkListing(s *statusSnapshot) check {
	c := check{ID: "listing", Status: statusOK, FixVia: fixTool("metadata_plan")}
	for _, l := range s.Version.localizations() {
		loc := l.Str("locale")
		for _, req := range []struct{ attr, label string }{{"description", "description"}, {"keywords", "keywords"}, {"supportUrl", "support URL"}} {
			if strings.TrimSpace(l.Str(req.attr)) == "" {
				c.Items = append(c.Items, loc+": "+req.label+" missing")
			}
		}
		for f, attr := range map[applemeta.Field]string{applemeta.FieldKeywords: "keywords", applemeta.FieldPromotionalText: "promotionalText", applemeta.FieldDescription: "description", applemeta.FieldWhatsNew: "whatsNew"} {
			if msg := limitIssue(loc, f, l.Str(attr)); msg != "" {
				c.Items = append(c.Items, msg)
			}
		}
	}
	for _, l := range s.AppInfoLocs {
		loc := l.Str("locale")
		for f, attr := range map[applemeta.Field]string{applemeta.FieldName: "name", applemeta.FieldSubtitle: "subtitle"} {
			if msg := limitIssue(loc, f, l.Str(attr)); msg != "" {
				c.Items = append(c.Items, msg)
			}
		}
		if strings.TrimSpace(l.Str("name")) == "" { // trusted: emptiness check
			c.Items = append(c.Items, loc+": name missing")
		}
		if strings.TrimSpace(l.Str("privacyPolicyUrl")) == "" {
			c.Items = append(c.Items, loc+": privacy policy URL missing")
		}
	}
	slices.Sort(c.Items)
	c.FixVia.Args = map[string]any{"app": s.App.ID, "platform": string(s.Platform)}
	if len(c.Items) > 0 {
		c.Status, c.Detail = statusBlock, fmt.Sprintf("%d listing problem(s); first: %s", len(c.Items), c.Items[0])
	} else {
		c.Detail, c.FixVia = "every locale has the required fields within limits", nil
	}
	return c
}

func checkScreenshots(s *statusSnapshot) check {
	c := check{ID: "screenshots", Status: statusOK, FixVia: fixTool("screenshots_plan")}
	supportsIPad := false
	for _, sets := range s.Screenshots {
		for _, set := range sets {
			if strings.HasPrefix(string(set.Display), "APP_IPAD") {
				supportsIPad = true
			}
		}
	}
	for _, ps := range s.Library {
		if slices.ContainsFunc(ps, assetlib.Placement.IPad) {
			supportsIPad = true
		}
	}
	required := applemeta.RequiredDisplays(s.Platform, supportsIPad)
	watchOnly := s.Devices != nil && s.Devices.Watch && !s.Devices.IPhone && !s.Devices.IPad
	imessageOnly := s.Platform == tool.IOS && imessageOnlySets(s)
	switch {
	case watchOnly:
		required = [][]applemeta.DisplayType{watchDisplays}
	case imessageOnly:
		// Only iMessage sets exist: the iMessage slots stand in for iPhone.
		required = [][]applemeta.DisplayType{{applemeta.IMessageIPhone67, applemeta.IMessageIPhone65}}
	case s.Devices != nil && s.Devices.Watch:
		required = append(required, watchDisplays) // the build bundles a watch app
	}
	// The API does not say whether a build runs on iPad (thinning lists iPad
	// models for iPhone-only apps too), so an iOS version with no iPad
	// screenshots anywhere is never reported as covered.
	ipadUnknown := s.Platform == tool.IOS && !supportsIPad && !watchOnly && !imessageOnly
	if ipadUnknown {
		ipad := applemeta.RequiredDisplays(s.Platform, true)
		if len(ipad) > len(applemeta.RequiredDisplays(s.Platform, false)) {
			c.Items = append(c.Items, fmt.Sprintf("%s: no iPad screenshots; if the build supports iPad, %s is required", s.AppAttrs.Str("primaryLocale"), joinDisplays(ipad[len(ipad)-1])))
		}
	}
	primary := s.AppAttrs.Str("primaryLocale")
	warn := ipadUnknown && len(c.Items) > 0
	for _, l := range s.Version.localizations() {
		loc := l.Str("locale")
		has := map[applemeta.DisplayType]bool{}
		for _, set := range s.Screenshots[loc] {
			if len(set.States) > 0 {
				has[set.Display] = true
			}
			for _, st := range set.States {
				switch st {
				case "COMPLETE":
				case "FAILED":
					c.Items = append(c.Items, fmt.Sprintf("%s: %s has a FAILED screenshot", loc, set.Display))
					c.Status = statusBlock
				default:
					c.Items = append(c.Items, fmt.Sprintf("%s: %s has a screenshot in state %s", loc, set.Display, st))
					warn = true
				}
			}
		}
		lib := dedupeLibrary(s.Library[loc], s.Screenshots[loc])
		libShots := 0
		for _, p := range lib {
			if p.Type != assetlib.TypeScreenshot {
				continue
			}
			libShots++
			switch b := p.Blocker(); {
			case p.Failed():
				c.Items = append(c.Items, fmt.Sprintf("%s: %s library screenshot %s", loc, p.Group, b))
				c.Status = statusBlock
			case b != "":
				// Not usable, so it fills no slot; a slot left empty blocks below.
				c.Items = append(c.Items, fmt.Sprintf("%s: %s library screenshot %s", loc, p.Group, b))
				warn = true
			}
			if w := p.Warning(); w != "" {
				c.Items = append(c.Items, fmt.Sprintf("%s: %s library screenshot %s", loc, p.Group, w))
				warn = true
			}
		}
		for _, g := range assetlib.UnknownGroups(lib) {
			c.Items = append(c.Items, fmt.Sprintf("%s: unknown placement group %s", loc, g))
		}
		if loc != primary && len(has) == 0 && libShots == 0 {
			continue // falls back to the primary locale's screenshots
		}
		for _, group := range required {
			if !slices.ContainsFunc(group, func(d applemeta.DisplayType) bool { return has[d] || assetlib.Covers(lib, d) }) {
				c.Items = append(c.Items, fmt.Sprintf("%s: no screenshots for %s", loc, joinDisplays(group)))
				c.Status = statusBlock
			}
		}
	}
	slices.Sort(c.Items)
	if s.LibraryErr != "" {
		c.Items = append(c.Items, "Asset Library could not be read ("+s.LibraryErr+"); slots filled only there are not counted")
	}
	switch {
	case c.Status == statusBlock:
		c.Detail = "required screenshots missing or failed"
	case warn:
		c.Status, c.Detail = statusWarn, "some screenshots are still processing or iPad support is unknown"
	default:
		c.Detail, c.FixVia = "required display types covered", nil
	}
	return c
}

// buildDevices is which device kinds a build's App bundle ships to.
type buildDevices struct{ IPhone, IPad, Watch bool }

// watchDisplays is "at least one Apple Watch slot".
var watchDisplays = []applemeta.DisplayType{applemeta.WatchUltra, applemeta.WatchSeries10, applemeta.WatchSeries7, applemeta.WatchSeries4, applemeta.WatchSeries3}

// imessageOnlySets reports a version whose only screenshots are iMessage
// sets (no app sets, no library screenshots): an iMessage-only app.
func imessageOnlySets(s *statusSnapshot) bool {
	imessage := false
	for _, sets := range s.Screenshots {
		for _, set := range sets {
			if len(set.States) == 0 {
				continue
			}
			if !strings.HasPrefix(string(set.Display), "IMESSAGE_") {
				return false
			}
			imessage = true
		}
	}
	for _, ps := range s.Library {
		if slices.ContainsFunc(ps, func(p assetlib.Placement) bool { return p.Type == assetlib.TypeScreenshot }) {
			return false
		}
	}
	return imessage
}

// dedupeLibrary drops placements that mirror a set screenshot: Apple shows
// one record through both paths, so it is counted (and reported) once, via
// its set.
func dedupeLibrary(ps []assetlib.Placement, sets []screenshotSet) []assetlib.Placement {
	ids := map[string]bool{}
	for _, set := range sets {
		for _, id := range set.IDs {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return ps
	}
	return slices.DeleteFunc(slices.Clone(ps), func(p assetlib.Placement) bool {
		return p.Type == assetlib.TypeScreenshot && (ids[p.AssetID] || ids[p.ID])
	})
}

func joinDisplays(g []applemeta.DisplayType) string {
	parts := make([]string, len(g))
	for i, d := range g {
		parts[i] = string(d)
	}
	return strings.Join(parts, " or ")
}

func checkReviewDetail(s *statusSnapshot) check {
	c := check{ID: "review_detail", FixVia: fixTool("appinfo_update")}
	d, ok := s.Version.one("appStoreReviewDetail", "appStoreReviewDetails")
	if !ok {
		c.Status, c.Detail = statusBlock, "no App Review contact for this version"
		return c
	}
	for _, a := range []string{"contactFirstName", "contactLastName", "contactPhone", "contactEmail"} {
		if strings.TrimSpace(d.Str(a)) == "" {
			c.Items = append(c.Items, a+" missing")
		}
	}
	if req, _ := d.Bool("demoAccountRequired"); req && (d.Str("demoAccountName") == "" || d.Str("demoAccountPassword") == "") {
		c.Items = append(c.Items, "demo account required but name/password missing")
	}
	if len(c.Items) > 0 {
		c.Status, c.Detail = statusBlock, "App Review contact incomplete"
		addAttachments(&c, s)
		return c
	}
	c.Status, c.Detail, c.FixVia = statusOK, "App Review contact set", nil
	if req, set := d.Bool("demoAccountRequired"); !set || !req {
		c.Detail += "; no demo account (add one if the app needs a login)"
	}
	addAttachments(&c, s)
	return c
}

// addAttachments lists the App Review attachments (informational only).
func addAttachments(c *check, s *statusSnapshot) {
	switch {
	case s.AttachmentsErr != "":
		c.Items = append(c.Items, "App Review attachments could not be read ("+s.AttachmentsErr+")")
	case len(s.ReviewAttachments) > 0:
		c.Items = append(c.Items, fmt.Sprintf("%d App Review attachment(s), file names under untrusted", len(s.ReviewAttachments)))
		for _, n := range s.ReviewAttachments {
			c.Untrusted = append(c.Untrusted, tool.Untrusted(n))
		}
	}
}

// ageRatingOptional are declaration attributes that may legitimately be null.
var ageRatingOptional = []string{"kidsAgeBand", "ageRatingOverride", "ageRatingOverrideV2", "koreaAgeRatingOverride", "developerAgeRatingInfoUrl"}

// koreaOnly reports a declaration attribute required only for distribution
// in South Korea (GRAC).
func koreaOnly(attr string) bool {
	a := strings.ToLower(attr)
	return strings.HasPrefix(a, "grac") || strings.HasPrefix(a, "korea")
}

func checkAgeRating(s *statusSnapshot) check {
	c := ageRatingAnswers(s)
	if c.Status == statusBlock || c.Status == statusWarn {
		if releasePhase(s) == phaseMissing || !s.AppInfoEditable {
			c.FixVia = prepareVersionFix(s)
			c.Detail += "; prepare a new version with release_prepare, then answer with appinfo_update"
		} else {
			c.FixVia = fixTool("appinfo_update")
		}
	}
	if s.AgeTier != "" && s.LiveAgeTier != "" && s.AgeTier != s.LiveAgeTier {
		c.Detail += fmt.Sprintf("; note: rating changes from %s (live) to %s", s.LiveAgeTier, s.AgeTier)
	}
	return c
}

func ageRatingAnswers(s *statusSnapshot) check {
	c := check{ID: "age_rating"}
	if s.AgeRating == nil {
		c.Status, c.Detail = statusBlock, "no age rating declaration"
		return c
	}
	var korea []string
	for k, v := range s.AgeRating.Attributes {
		if v != nil || slices.Contains(ageRatingOptional, k) {
			continue
		}
		if koreaOnly(k) {
			korea = append(korea, k)
		} else {
			c.Items = append(c.Items, k)
		}
	}
	slices.Sort(c.Items)
	slices.Sort(korea)
	semantic := ageRatingSemantics(s.AgeRating)
	switch {
	case len(c.Items) > 0:
		c.Status, c.Detail = statusBlock, fmt.Sprintf("%d age rating question(s) unanswered; Apple refuses the submission until they are answered", len(c.Items))
		c.NonBlocking = semantic
	case len(semantic) > 0:
		c.Status, c.Detail = statusWarn, "age rating answers are inconsistent with the 2025 questionnaire"
		c.Items = semantic
	default:
		c.Status, c.Detail = statusOK, "age rating declaration complete"
	}
	if len(korea) > 0 {
		status, reason := statusInfo, "needed only for South Korea (availability unknown)"
		if s.KoreaAvailable != nil {
			if *s.KoreaAvailable {
				status, reason = statusWarn, "required because the app is available in South Korea"
			} else {
				reason = "not required because the app is unavailable in South Korea"
			}
		}
		detail := fmt.Sprintf("%d Korea (GRAC) age rating question(s) unanswered; %s", len(korea), reason)
		if c.Status == statusOK {
			c.Status, c.Detail, c.Items = status, detail, korea
		} else {
			c.Detail += "; " + detail
			if len(c.NonBlocking) == 0 {
				c.NonBlocking = korea
			} else {
				c.NonBlocking = append(c.NonBlocking, korea...)
			}
		}
	}
	return c
}

// ageRatingSemantics lists 2025 questionnaire answers that contradict each
// other (the null check catches unanswered ones).
func ageRatingSemantics(decl *tool.Resource) []string {
	var out []string
	noURL := decl.Str("developerAgeRatingInfoUrl") == ""
	for _, k := range []string{"ageAssurance", "socialMediaAgeRestricted"} {
		if v, _ := decl.Bool(k); v && noURL {
			out = append(out, k+" is true but developerAgeRatingInfoUrl is empty")
		}
	}
	if decl.Str("ageRatingOverride") != "" && decl.Attributes["ageRatingOverrideV2"] == nil {
		out = append(out, "legacy ageRatingOverride set but ageRatingOverrideV2 empty: re-answer the 2025 questionnaire")
	}
	return out
}

func checkContentRights(s *statusSnapshot) check {
	if s.AppAttrs.Str("contentRightsDeclaration") == "" {
		return check{ID: "content_rights", Status: statusBlock, Detail: "content rights not declared", FixVia: fixTool("appinfo_update")}
	}
	return check{ID: "content_rights", Status: statusOK, Detail: s.AppAttrs.Str("contentRightsDeclaration")}
}

func checkPricing(s *statusSnapshot) check {
	c := check{ID: "pricing_availability", FixVia: fixURL(ascURL(s.App.ID, "distribution/pricing"))}
	if !s.PriceSet {
		c.Items = append(c.Items, "no price schedule")
	}
	if !s.AvailabilitySet {
		if s.AvailabilityErr != "" {
			c.Items = append(c.Items, "cannot verify "+s.AvailabilityErr)
			c.Status, c.Detail = statusBlock, "pricing and availability could not be verified"
			return c
		}
		c.Items = append(c.Items, "no territory availability")
	}
	if len(c.Items) > 0 {
		c.Status, c.Detail = statusBlock, "pricing and availability not set"
		return c
	}
	c.Status, c.Detail, c.FixVia = statusOK, "price schedule and availability set", nil
	return c
}

func checkChinaCompliance(s *statusSnapshot) check {
	c := check{ID: "china_compliance"}
	switch {
	case s.AvailabilityErr != "":
		c.Status, c.Detail = statusInfo, "China mainland availability unknown: "+s.AvailabilityErr
	case s.AvailabilitySet && s.ChinaAvailable == nil:
		c.Status, c.Detail = statusInfo, "China mainland availability unknown: incomplete territory availability response"
	case !s.AvailabilitySet || !*s.ChinaAvailable:
		c.Status, c.Detail = statusOK, "not available in China mainland"
	default:
		c.Status = statusWarn
		c.Detail = "The API does not report declaration status. An Account Holder or Admin must check both declarations under General → App Compliance. " +
			"For regulated features offered in China mainland, provide the applicable AI-generated or synthetic content filing details and Security Assessment proof and report. " +
			"New apps need verification before distribution there. Existing apps must be verified by 2027-01-31 to remain available in China mainland; other storefronts are unaffected."
		c.Items = []string{"aigc_declaration", "security_assessment"}
		c.FixVia = fixURL(ascURL(s.App.ID, "distribution/info"))
	}
	return c
}

// Product readiness by state. IAP states are the version state when the
// product has versions, else InAppPurchaseState; subscriptions use
// Subscription.state.
var (
	iapReady       = []string{"READY_FOR_REVIEW", "READY_TO_SUBMIT"}
	iapPending     = []string{"PREPARE_FOR_SUBMISSION", "MISSING_METADATA", "WAITING_FOR_UPLOAD", "DEVELOPER_ACTION_NEEDED", "REJECTED", "DEVELOPER_REJECTED"}
	subReady       = []string{"READY_TO_SUBMIT"}
	subPending     = []string{"MISSING_METADATA", "DEVELOPER_ACTION_NEEDED", "REJECTED"}
	productPending = map[bool][]string{true: iapPending, false: subPending}
)

func checkProducts(s *statusSnapshot) check {
	c := check{ID: "in_app_products", Status: statusOK}
	var ready, pending []string
	for name, st := range s.IAPs {
		switch {
		case slices.Contains(iapReady, st):
			ready = append(ready, "iap "+name)
		case slices.Contains(productPending[true], st):
			pending = append(pending, "iap "+name+": "+st)
		}
	}
	for name, st := range s.Subscriptions {
		switch {
		case slices.Contains(subReady, st):
			ready = append(ready, "subscription "+name)
		case slices.Contains(productPending[false], st):
			pending = append(pending, "subscription "+name+": "+st)
		}
	}
	slices.Sort(ready)
	slices.Sort(pending)
	c.Items = append(ready, pending...)
	switch {
	case len(pending) > 0:
		c.Status, c.FixVia = statusWarn, fixTool("iap_list")
		c.Detail = fmt.Sprintf("%d product(s) not ready; %d ready, release_submit attaches those", len(pending), len(ready))
	case len(ready) > 0:
		c.Detail = fmt.Sprintf("%d product(s) ready; release_submit attaches them (attach_first_time_products:false skips them)", len(ready))
	default:
		c.Detail = "no products waiting for review"
	}
	if len(s.ProductsTruncated) > 0 {
		// A partial list may hide first-time products: never report "ready" from it.
		c.Status, c.FixVia = statusWarn, fixTool("iap_list")
		c.Detail = strings.Join(s.ProductsTruncated, "; ") + "; " + c.Detail
	}
	return c
}

// fetchPrivacy reads the App Privacy publish state through the web session
// (one request). Any failure leaves the check manual; it never fails the
// status.
func fetchPrivacy(ctx context.Context, env *tool.Env, s *statusSnapshot) {
	if env.Web == nil {
		s.PrivacyErr = tool.ErrWebSessionRequired
		return
	}
	resp, err := env.Web.Get(ctx, "/v1/apps/"+s.App.ID+"/dataUsagePublishState", nil)
	if err != nil {
		s.PrivacyErr = err
		return
	}
	if r, ok := resp.First(); ok {
		if v, ok := r.Bool("published"); ok {
			s.PrivacyPublished = &v
		}
	}
}

func checkPrivacy(s *statusSnapshot) check {
	page := ascURL(s.App.ID, "distribution/privacy")
	if p := s.PrivacyPublished; p != nil {
		if *p {
			return check{ID: "app_privacy", Status: statusOK, Detail: "App Privacy answers are published (read via the web session)"}
		}
		return check{
			ID: "app_privacy", Status: statusBlock,
			Detail: "App Privacy answers are not published; App Review refuses the submission until they are",
			FixVia: &fixVia{Tool: "privacy_plan", Args: map[string]any{"app": s.App.ID}, Manual: page},
		}
	}
	c := check{ID: "app_privacy", Status: statusManual, FixVia: fixURL(page)}
	c.Detail = "not readable via the API; confirm App Privacy answers are current in App Store Connect"
	if !s.PriorReleased {
		c.Detail = "first release: App Privacy must be published in App Store Connect (not available via the API)"
	}
	switch {
	case errors.Is(s.PrivacyErr, tool.ErrWebSessionRequired):
		c.Detail += "; or sign the user in (web_login, or `app-store-connect-mcp web login`) so privacy_get/privacy_plan can read and publish it"
	case s.PrivacyErr != nil:
		c.Detail += "; the web-session read failed (" + tool.BodyFor(s.PrivacyErr).Error + ")"
	}
	return c
}

// medicalDeviceApplies reports Apple's criteria for the regulated medical
// device declaration: a Health & Fitness or Medical category, or an age
// rating with frequent medical or treatment information.
func (s *statusSnapshot) medicalDeviceApplies() bool {
	if slices.Contains(s.Categories, "HEALTH_AND_FITNESS") || slices.Contains(s.Categories, "MEDICAL") {
		return true
	}
	return s.AgeRating != nil && s.AgeRating.Str("medicalOrTreatmentInformation") == "FREQUENT_OR_INTENSE"
}

// fetchMedicalDevice reads the regulated medical device requirement through
// the web session (two requests), only for apps it applies to. Any failure
// leaves the check manual; it never fails the status.
func fetchMedicalDevice(ctx context.Context, env *tool.Env, s *statusSnapshot) {
	if !s.medicalDeviceApplies() {
		return
	}
	if env.Portal == nil {
		s.MedicalDeviceErr = tool.ErrWebSessionRequired
		return
	}
	req, err := tool.ReadMedicalDeviceRequirement(ctx, env.Portal, s.App.ID)
	if err != nil {
		s.MedicalDeviceErr = err
		return
	}
	s.MedicalDevice = &req
}

// checkMedicalDevice is the regulated medical device declaration; false
// when it does not apply or Apple lists no such requirement for the app.
func checkMedicalDevice(s *statusSnapshot) (check, bool) {
	if !s.medicalDeviceApplies() {
		return check{}, false
	}
	page := ascURL(s.App.ID, "distribution/info")
	if err := s.MedicalDeviceErr; err != nil {
		c := check{ID: "medical_device", Status: statusManual, FixVia: fixURL(page)}
		c.Detail = "Health & Fitness and Medical apps must declare whether they are a regulated medical device (App Information > App Store Regulations & Permits); not readable via the API: check it in App Store Connect, or sign the user in (web_login) so medical_device_get/medical_device_set can read and set it"
		if !errors.Is(err, tool.ErrWebSessionRequired) {
			c.Detail += "; the web-session read failed (" + tool.BodyFor(err).Error + ")"
		}
		return c, true
	}
	r := s.MedicalDevice
	switch {
	case r == nil || r.ID == "":
		return check{}, false
	case r.Answered():
		return check{ID: "medical_device", Status: statusOK, Detail: "regulated medical device status is declared (read via the web session)"}, true
	}
	return check{
		ID: "medical_device", Status: statusBlock,
		Detail: "regulated medical device status is not declared; Apple refuses the submission of Health & Fitness and Medical apps until it is",
		FixVia: &fixVia{Tool: "medical_device_set", Args: map[string]any{"app": s.App.ID}, Manual: page},
	}, true
}

func checkSubmission(s *statusSnapshot) check {
	c := check{ID: "submission", Status: statusOK, Detail: "no review submission in flight"}
	if s.Submission == nil {
		return c
	}
	st := s.Submission.Str("state")
	switch st {
	case "WAITING_FOR_REVIEW", "IN_REVIEW":
		if s.Version == nil || s.lockedState() != "" {
			c.Status = statusInfo
			c.Detail = "a submission is " + st + ", waiting for Apple; release_review_status tracks it"
			return c
		}
		// An editable version while another submission is with Apple: a new
		// submission must wait. Cancelling is the user's call, never a fix.
		c.Status, c.FixVia = statusBlock, fixTool("release_review_status")
		c.Detail = "another submission is " + st + "; release_submit must wait until Apple finishes it (release_cancel would withdraw it and lose its queue place, only if the user asks)"
	case "UNRESOLVED_ISSUES":
		c.Status, c.FixVia = statusWarn, fixURL(ascURL(s.App.ID, "distribution/reviewsubmissions"))
		c.Detail = "a submission has unresolved issues; fix them, then release_submit resubmits it"
	default:
		c.Detail = "draft submission (" + st + ") will be reused by release_submit"
	}
	return c
}

func checkPhased(s *statusSnapshot) check {
	c := check{ID: "phased_release", Status: statusOK}
	p, ok := s.Version.one("appStoreVersionPhasedRelease", "appStoreVersionPhasedReleases")
	if !ok {
		c.Detail = "not enabled (immediate release to all users)"
		return c
	}
	c.Detail = "phased release " + p.Str("phasedReleaseState")
	if day, ok := p.Int("currentDayNumber"); ok && day > 0 {
		c.Detail += fmt.Sprintf(", day %d of 7", day)
	}
	return c
}
