package pagecomp

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestHierarchySpansTablesMediaAndValidate(t *testing.T) {
	raw := []byte(`<!doctype html>
<html lang="en">
<head>
  <title>Route &amp; Design Monitor</title>
  <base href="https://data.example.org/catalog/">
  <meta name="description" content="Structured fixture">
</head>
<body>
  <header><nav aria-label="Primary"><a href="/home">Home</a></nav></header>
  <main>
    <article>
      <h1 id="top">Global Fares Q4</h1>
      <p>Updated schedule with <a href="routes/tyo">Tokyo <span>Express</span></a> rates.</p>
      <figure>
        <img src="img/cabin.jpg" alt="Oak interior">
        <figcaption>Minimalist cabin layout</figcaption>
      </figure>
      <table>
        <caption>Lowest Fares</caption>
        <thead><tr><th>Route</th><th>Fare</th><th>Window</th></tr></thead>
        <tbody><tr><td>SLC-TYO</td><td><span>USD</span> <b>612</b></td><td>Dec</td></tr></tbody>
      </table>
    </article>
    <aside role="complementary"><p>Promotional banner text</p></aside>
  </main>
  <footer><p>Site footer notice</p></footer>
</body>
</html>`)

	doc, err := Extract(context.Background(), Input{
		Body:           raw,
		DocumentURL:    "https://origin.example.org/index.html",
		ContentType:    "text/html; charset=utf-8",
		Representation: RepHTTPHTML,
	}, DefaultOptions())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if err := Validate(doc, raw); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if doc.Input.EffectiveBaseURL != "https://data.example.org/catalog/" {
		t.Fatalf("effective base url = %q", doc.Input.EffectiveBaseURL)
	}
	if doc.Coverage.Status != CoverageComplete {
		t.Fatalf("coverage status = %q, limits=%v reasons=%v", doc.Coverage.Status, doc.Coverage.LimitsReached, doc.Coverage.Reasons)
	}

	// Verify heading, inline link text with exact spans on both <p> and child <a>, and separation from aside/footer.
	var foundH1, foundP, foundA, foundAside bool
	for _, c := range doc.Components {
		switch {
		case c.Kind == "heading" && c.Tag == "h1":
			foundH1 = true
			if c.Text != "Global Fares Q4" {
				t.Fatalf("h1 text = %q", c.Text)
			}
			if c.Span == nil || c.Span.Precision != PrecisionExactToken {
				t.Fatalf("h1 span = %+v, want exact_token", c.Span)
			}
		case c.Tag == "p" && strings.Contains(c.Text, "Tokyo Express"):
			foundP = true
			if c.Text != "Updated schedule with Tokyo Express rates." {
				t.Fatalf("p text = %q", c.Text)
			}
			if strings.Contains(c.Text, "Promotional") || strings.Contains(c.Text, "footer") {
				t.Fatalf("paragraph merged unrelated sibling text: %q", c.Text)
			}
		case c.Kind == "link" && c.Attrs["href"] == "routes/tyo":
			foundA = true
			if c.Text != "Tokyo Express" {
				t.Fatalf("link text = %q", c.Text)
			}
			if len(c.TextRuns) != 2 {
				t.Fatalf("link text_runs len = %d, want 2: %+v", len(c.TextRuns), c.TextRuns)
			}
			for _, tr := range c.TextRuns {
				if tr.Span == nil || tr.Span.Precision != PrecisionExactToken {
					t.Fatalf("child link text run lost exact span: %+v", tr)
				}
			}
		case c.Tag == "aside":
			foundAside = true
			if c.Attrs["role"] != "complementary" {
				t.Fatalf("aside attrs = %+v", c.Attrs)
			}
		}
	}
	if !foundH1 || !foundP || !foundA || !foundAside {
		t.Fatalf("missing expected components: h1=%v p=%v a=%v aside=%v", foundH1, foundP, foundA, foundAside)
	}

	// Verify table extraction.
	if len(doc.Tables) != 1 {
		t.Fatalf("tables len = %d, want 1", len(doc.Tables))
	}
	tbl := doc.Tables[0]
	if tbl.Caption != "Lowest Fares" || len(tbl.Headers) != 3 || len(tbl.Rows) != 1 || tbl.Rows[0][1] != "USD 612" {
		t.Fatalf("unexpected table: %+v", tbl)
	}

	// Verify media + figure caption + base URL resolution.
	if len(doc.Media) != 1 {
		t.Fatalf("media len = %d, want 1", len(doc.Media))
	}
	med := doc.Media[0]
	if med.SrcResolved != "https://data.example.org/catalog/img/cabin.jpg" || med.Alt != "Oak interior" || med.Caption != "Minimalist cabin layout" {
		t.Fatalf("unexpected media: %+v", med)
	}

	// Verify link resolution respected <base href>.
	foundResolvedLink := false
	for _, r := range doc.Relationships {
		if r.Kind == "resource_ref" && r.RawRef == "routes/tyo" && r.TargetURL == "https://data.example.org/catalog/routes/tyo" {
			foundResolvedLink = true
		}
	}
	if !foundResolvedLink {
		t.Fatalf("missing resolved base-href relationship in %+v", doc.Relationships)
	}
}

func TestInlineSplitWordAndPhraseRecovery(t *testing.T) {
	raw := []byte(`<html><body>
<p>Continue with <span>Example</span> <strong>ID</strong></p>
<p><span>Ex</span><span>ample</span> Portal</p>
<aside><p>Sponsored Card</p></aside>
<footer><p>Legal Footer</p></footer>
</body></html>`)

	doc, err := Extract(context.Background(), Input{Body: raw, ContentType: "text/html"}, DefaultOptions())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if err := Validate(doc, raw); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	var texts []string
	for _, c := range doc.Components {
		if c.Tag == "p" {
			texts = append(texts, c.Text)
		}
	}
	want := []string{
		"Continue with Example ID",
		"Example Portal",
		"Sponsored Card",
		"Legal Footer",
	}
	if len(texts) != len(want) {
		t.Fatalf("paragraph texts = %#v, want %#v", texts, want)
	}
	for i := range want {
		if texts[i] != want[i] {
			t.Fatalf("p[%d] = %q, want %q", i, texts[i], want[i])
		}
	}
}

func TestAdversarialHiddenInertControlsAndValueRedaction(t *testing.T) {
	raw := []byte(`<!doctype html>
<html><body>
  <aside role="banner" aria-hidden="true">
    <input type="password" id="pw-lone" name="pass" autocomplete="current-password" value="TOP_SECRET_ALPHA">
    <label for="pw-lone">Account Passcode</label>
    <script>fetch("https://collect.example.net/hook");</script>
  </aside>
  <form id="f1" action="/login" method="post">
    <input type="hidden" name="csrf" value="SECRET_TOKEN_999">
    <label>Email <input type="email" name="user" value="user@example.org"></label>
    <textarea name="notes">PRIVATE_TEXTAREA_CONTENT</textarea>
    <button type="submit" disabled formaction="/override">Go</button>
  </form>
  <input type="text" name="ext" form="f1" value="OUTSIDE_FORM_SECRET">
  <template>
    <form id="tpl-form" action="/tpl"><input type="password" name="tpl_pw" value="TPL_SECRET_VALUE"></form>
  </template>
  <noscript><img src="/pixel.gif" alt="noscript tracker"></noscript>
</body></html>`)

	doc, err := Extract(context.Background(), Input{
		Body:           raw,
		DocumentURL:    "https://portal.example.org/sign-in",
		ContentType:    "text/html",
		Representation: RepHTTPHTML,
	}, DefaultOptions())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if err := Validate(doc, raw); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	canon, err := doc.MarshalCanonical()
	if err != nil {
		t.Fatalf("MarshalCanonical: %v", err)
	}
	for _, secret := range []string{
		"TOP_SECRET_ALPHA",
		"SECRET_TOKEN_999",
		"user@example.org",
		"PRIVATE_TEXTAREA_CONTENT",
		"OUTSIDE_FORM_SECRET",
		"TPL_SECRET_VALUE",
	} {
		if bytes.Contains(canon, []byte(secret)) {
			t.Fatalf("marshaled output leaked redacted control value %q", secret)
		}
	}

	// Verify form-less password control inside spoofed/hidden aside is still indexed.
	var foundLonePW, foundExtForm, foundTplPW, foundDisabledBtn bool
	for _, ctrl := range doc.Controls {
		switch {
		case ctrl.ID == "pw-lone":
			foundLonePW = true
			if ctrl.FormAssociation != "none" || ctrl.Type != "password" || !ctrl.HiddenDeclared || !ctrl.ValueRedacted || ctrl.LabelText != "Account Passcode" {
				t.Fatalf("unexpected form-less password control: %+v", ctrl)
			}
		case ctrl.Name == "ext":
			foundExtForm = true
			if ctrl.FormAssociation != "form_attribute" || ctrl.FormID == "" || !ctrl.ValueRedacted {
				t.Fatalf("unexpected html form= control: %+v", ctrl)
			}
		case ctrl.Name == "tpl_pw":
			foundTplPW = true
			if !ctrl.Inert || !ctrl.ValueRedacted {
				t.Fatalf("unexpected template password control: %+v", ctrl)
			}
		case ctrl.Tag == "button":
			foundDisabledBtn = true
			if !ctrl.Disabled || ctrl.FormActionURL != "https://portal.example.org/override" {
				t.Fatalf("unexpected button control: %+v", ctrl)
			}
		}
	}
	if !foundLonePW || !foundExtForm || !foundTplPW || !foundDisabledBtn {
		t.Fatalf("missing controls: lone=%v ext=%v tpl=%v btn=%v", foundLonePW, foundExtForm, foundTplPW, foundDisabledBtn)
	}

	// Verify script hidden inside aside is still indexed and statically scanned.
	if len(doc.Scripts) != 1 || doc.Scripts[0].StaticSyntax == nil || len(doc.Scripts[0].StaticSyntax.LiteralURLs) != 1 || doc.Scripts[0].StaticSyntax.LiteralURLs[0] != "https://collect.example.net/hook" {
		t.Fatalf("script inside aside not preserved: %+v", doc.Scripts)
	}

	// Verify <noscript> preserved with inert=true and exact span.
	foundNoscript := false
	for _, c := range doc.Components {
		if c.Tag == "noscript" {
			foundNoscript = true
			if !c.Inert {
				t.Fatalf("noscript should have inert=true")
			}
		}
	}
	if !foundNoscript {
		t.Fatalf("missing noscript component")
	}
}

func TestAmbiguousFormAndLabelIDs(t *testing.T) {
	raw := []byte(`<html><body>
  <form id="dup" action="/a"></form>
  <form id="dup" action="/b"></form>
  <input id="field" name="x" form="dup">
  <input id="field" name="y">
  <label for="field">Shared Label</label>
</body></html>`)

	doc, err := Extract(context.Background(), Input{Body: raw, ContentType: "text/html"}, DefaultOptions())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if err := Validate(doc, raw); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	var sawAmbigForm, sawAmbigLabel bool
	for _, ctrl := range doc.Controls {
		if ctrl.Name == "x" && ctrl.FormAssociation == "ambiguous_form_attribute" {
			sawAmbigForm = true
		}
	}
	for _, rel := range doc.Relationships {
		if rel.Kind == "label_for_control" && rel.Ambiguous {
			sawAmbigLabel = true
		}
	}
	if !sawAmbigForm || !sawAmbigLabel {
		t.Fatalf("expected ambiguity flags: form=%v label=%v rels=%+v ctrls=%+v", sawAmbigForm, sawAmbigLabel, doc.Relationships, doc.Controls)
	}
}

func TestFramesExplicitCoverageGap(t *testing.T) {
	raw := []byte(`<html><body><main><h1>Portal</h1><iframe src="/auth/embed" title="Sign In" sandbox="allow-scripts"></iframe></main></body></html>`)
	doc, err := Extract(context.Background(), Input{
		Body:        raw,
		DocumentURL: "https://app.example.org/home",
		ContentType: "text/html",
	}, DefaultOptions())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if err := Validate(doc, raw); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(doc.Frames) != 1 {
		t.Fatalf("frames len = %d, want 1", len(doc.Frames))
	}
	fr := doc.Frames[0]
	if fr.SrcResolved != "https://app.example.org/auth/embed" || fr.ContentCoverage != "unavailable_static_html" || fr.Sandbox != "allow-scripts" {
		t.Fatalf("unexpected frame: %+v", fr)
	}
	if doc.Coverage.Frames != CoveragePartial {
		t.Fatalf("coverage.frames = %q, want partial", doc.Coverage.Frames)
	}
}

func TestMalformedHTMLRepairsAndDuplicateTokenPrecision(t *testing.T) {
	raw := []byte(`<p>Repeat</p><p>Repeat</p><table><tr><td>Cell</td></tr></table><p><b>bold <i>both</b> italic</i></p>`)
	doc, err := Extract(context.Background(), Input{Body: raw, ContentType: "text/html"}, DefaultOptions())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if err := Validate(doc, raw); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	var inferredImplicit, dupPCount int
	for _, c := range doc.Components {
		if c.Inferred && c.RepairReason == "implicit_element" {
			inferredImplicit++
		}
		if c.Tag == "p" && c.Text == "Repeat" {
			dupPCount++
			if c.Span == nil || c.Span.Precision != PrecisionMultiplePossibleTokens || c.Span.CandidateCount < 2 {
				t.Fatalf("duplicate <p> should report multiple_possible_tokens: %+v", c.Span)
			}
			if len(c.TextRuns) != 1 || c.TextRuns[0].Span == nil || c.TextRuns[0].Span.Precision != PrecisionMultiplePossibleTokens || c.TextRuns[0].Span.CandidateCount != 2 {
				t.Fatalf("duplicate text run should report multiple_possible_tokens: %+v", c.TextRuns)
			}
		}
	}
	if inferredImplicit < 3 {
		t.Fatalf("expected implicit html/head/body inferred nodes, got %d", inferredImplicit)
	}
	if dupPCount != 2 {
		t.Fatalf("expected 2 Repeat paragraphs, got %d", dupPCount)
	}
	if doc.Coverage.Stats.InferredNodes < 4 {
		t.Fatalf("expected inferred html/head/body/tbody stats >= 4, got %+v", doc.Coverage.Stats)
	}
}

func TestScriptsDataBlocksRepeatedAndStaticSyntax(t *testing.T) {
	raw := []byte(`<!doctype html><html><head>
<script type="application/ld+json">{"@context":"https://schema.org","@type":"NewsArticle"}</script>
<script type="application/json">{invalid json</script>
<script type="module" src="/assets/app.js"></script>
<script>
// fetch("https://commented.example.org/ignored")
/* import "ignored-block-comment" */
import { init } from "./mod.js";
import("./lazy.js");
import(dynamicSpec);
const url = "https://api.example.org/v2/fares";
fetch(url);
fetch(` + "`https://dyn.example.org/${route}`" + `);
document.createElement("script");
</script>
<script>console.log("dup");</script>
<script>console.log("dup");</script>
</head><body></body></html>`)

	doc, err := Extract(context.Background(), Input{
		Body:        raw,
		DocumentURL: "https://site.example.org/",
		ContentType: "text/html",
	}, DefaultOptions())
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if err := Validate(doc, raw); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(doc.Scripts) != 6 {
		t.Fatalf("scripts len = %d, want 6", len(doc.Scripts))
	}

	// 0: valid JSON-LD data block
	s0 := doc.Scripts[0]
	if s0.Kind != "data_block" || s0.JSONValid == nil || !*s0.JSONValid || s0.StaticSyntax == nil || s0.StaticSyntax.Status != "not_applicable_data_block" {
		t.Fatalf("unexpected script[0]: %+v", s0)
	}
	// 1: invalid JSON data block
	s1 := doc.Scripts[1]
	if s1.Kind != "data_block" || s1.JSONValid == nil || *s1.JSONValid {
		t.Fatalf("unexpected script[1]: %+v", s1)
	}
	// 2: external module script
	s2 := doc.Scripts[2]
	if s2.Inline || s2.SrcResolved != "https://site.example.org/assets/app.js" || s2.StaticSyntax == nil || s2.StaticSyntax.Status != "unavailable_external_body" {
		t.Fatalf("unexpected script[2]: %+v", s2)
	}
	// 3: inline JS with static syntax scan
	s3 := doc.Scripts[3]
	if !s3.Inline || s3.Kind != "javascript" || s3.StaticSyntax == nil || s3.StaticSyntax.Status != CoverageComplete {
		t.Fatalf("unexpected script[3]: %+v", s3)
	}
	syn := s3.StaticSyntax
	if !syn.HasComputedRefs {
		t.Fatalf("expected has_computed_refs=true on dynamic import/template/var fetch")
	}
	wantImports := map[string]bool{"./mod.js": true, "./lazy.js": true}
	for _, imp := range syn.Imports {
		if !wantImports[imp] {
			t.Fatalf("unexpected import %q in %v", imp, syn.Imports)
		}
		delete(wantImports, imp)
	}
	if len(wantImports) != 0 {
		t.Fatalf("missing imports %v in %v", wantImports, syn.Imports)
	}
	if len(syn.LiteralURLs) != 1 || syn.LiteralURLs[0] != "https://api.example.org/v2/fares" {
		t.Fatalf("literal_urls = %v, want only non-commented literal URL", syn.LiteralURLs)
	}
	foundFetch, foundCreate := false, false
	for _, cn := range syn.CallNames {
		if cn == "fetch" {
			foundFetch = true
		}
		if cn == "document.createElement" {
			foundCreate = true
		}
	}
	if !foundFetch || !foundCreate {
		t.Fatalf("call_names = %v, missing fetch or document.createElement", syn.CallNames)
	}

	// 4 & 5: repeated identical inline scripts keep separate entries with identical body_sha256.
	if doc.Scripts[4].BodySHA256 == "" || doc.Scripts[4].BodySHA256 != doc.Scripts[5].BodySHA256 {
		t.Fatalf("repeated scripts should share body_sha256: %+v vs %+v", doc.Scripts[4], doc.Scripts[5])
	}
	if doc.Scripts[4].ComponentID == doc.Scripts[5].ComponentID {
		t.Fatalf("repeated scripts must preserve distinct component IDs")
	}
}

func TestScriptKindReadsTheTypeAttributeAsWritten(t *testing.T) {
	for typ, want := range map[string]string{
		"":                         "javascript",
		" Text/JavaScript ":        "javascript",
		"module":                   "javascript",
		"application/x-javascript": "javascript",
		"text/x-ecmascript":        "javascript",
		"text/javascript1.3":       "javascript",
		"text/jscript":             "javascript",
		"text/livescript":          "javascript",
		"application/ld+json":      "data_block",
		"application/vnd.x+json":   "data_block",
		"importmap":                "data_block",
		"speculationrules":         "data_block",
		"text/template":            "other",
		// What a browser compares is the whole value, so these name no script it runs.
		"text/javascript; charset=utf-8": "other",
		"text/javascript1.6":             "other",
		"text/x-javascript-template":     "other",
		"javascript":                     "other",
	} {
		if got := ScriptKind(typ); got != want {
			t.Errorf("ScriptKind(%q) = %q, want %q", typ, got, want)
		}
	}
}

func TestNonHTMLContentTypeUnsupported(t *testing.T) {
	for _, tc := range []struct {
		ct   string
		body string
	}{
		{"application/json", `{"ok":true}`},
		{"application/javascript", `console.log("hello");`},
		{"text/plain", "just plain text"},
	} {
		doc, err := Extract(context.Background(), Input{
			Body:        []byte(tc.body),
			ContentType: tc.ct,
		}, DefaultOptions())
		if err != nil {
			t.Fatalf("%s: Extract: %v", tc.ct, err)
		}
		if err := Validate(doc, []byte(tc.body)); err != nil {
			t.Fatalf("%s: Validate: %v", tc.ct, err)
		}
		if doc.Coverage.Status != CoverageUnsupported || doc.Coverage.HTMLTree != CoverageUnsupported || len(doc.Components) != 0 {
			t.Fatalf("%s: unexpected coverage/components: %+v (%d)", tc.ct, doc.Coverage, len(doc.Components))
		}
	}
}

func TestBudgetsPartialCoverageAndContextCancellation(t *testing.T) {
	raw := []byte(`<html><body><div><div><div><p>One</p><p>Two</p><p>Three</p></div></div></div></body></html>`)

	// Context cancellation returns error.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Extract(canceled, Input{Body: raw, ContentType: "text/html"}, DefaultOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}

	// Tight max_components produces honest partial coverage.
	opts := DefaultOptions()
	opts.Budgets.MaxComponents = 4
	doc, err := Extract(context.Background(), Input{Body: raw, ContentType: "text/html"}, opts)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if err := Validate(doc, raw); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if doc.Coverage.Status != CoveragePartial {
		t.Fatalf("expected partial coverage, got %+v", doc.Coverage)
	}
	foundLimit := false
	for _, lim := range doc.Coverage.LimitsReached {
		if lim == "max_components" {
			foundLimit = true
		}
	}
	if !foundLimit {
		t.Fatalf("expected max_components in limits_reached: %v", doc.Coverage.LimitsReached)
	}

	// Oversized input produces partial coverage with max_input_bytes.
	opts2 := DefaultOptions()
	opts2.Budgets.MaxInputBytes = 10
	doc2, err := Extract(context.Background(), Input{Body: raw, ContentType: "text/html"}, opts2)
	if err != nil {
		t.Fatalf("Extract oversized: %v", err)
	}
	if doc2.Coverage.Status != CoveragePartial || len(doc2.Coverage.LimitsReached) == 0 || doc2.Coverage.LimitsReached[0] != "max_input_bytes" {
		t.Fatalf("expected max_input_bytes partial coverage, got %+v", doc2.Coverage)
	}
}

func TestModuleSelectionMixAndChoose(t *testing.T) {
	raw := []byte(`<html><body>
  <h1>Design Trends</h1>
  <figure><img src="/img/chair.jpg" alt="Chair"><figcaption>Walnut chair</figcaption></figure>
  <table><tr><th>Item</th><th>Score</th></tr><tr><td>Oak</td><td>98</td></tr></table>
  <a href="/more">More</a>
  <input type="password" name="pw" value="secret">
  <iframe src="/frame"></iframe>
  <script>fetch("https://x.example.org");</script>
</body></html>`)

	sel, err := ParseModuleSelection([]string{"text", "tables", "media"})
	if err != nil {
		t.Fatalf("ParseModuleSelection: %v", err)
	}
	opts := DefaultOptions()
	opts.Modules = &sel
	doc, err := Extract(context.Background(), Input{Body: raw, DocumentURL: "https://mag.example.org/", ContentType: "text/html"}, opts)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if err := Validate(doc, raw); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(doc.Tables) != 1 || len(doc.Media) != 1 {
		t.Fatalf("expected tables and media populated: tables=%d media=%d", len(doc.Tables), len(doc.Media))
	}
	if len(doc.Controls) != 0 || len(doc.Frames) != 0 || len(doc.Scripts) != 0 {
		t.Fatalf("disabled modules should not emit entries: controls=%d frames=%d scripts=%d", len(doc.Controls), len(doc.Frames), len(doc.Scripts))
	}
	if doc.Coverage.Controls != CoverageNotRequested || doc.Coverage.Frames != CoverageNotRequested || doc.Coverage.Scripts != CoverageNotRequested || doc.Coverage.Links != CoverageNotRequested || doc.Coverage.ScriptSyntax != CoverageNotRequested {
		t.Fatalf("disabled modules must report not_requested: %+v", doc.Coverage)
	}
	if _, err := ParseModuleSelection([]string{"nonexistent"}); err == nil {
		t.Fatal("expected error for unknown parser module")
	}
}

func TestCacheContextIsolationAndDeterminism(t *testing.T) {
	raw := []byte(`<html><body><a href="docs/v2">API v2</a></body></html>`)
	cache := NewCache(16, 1<<20)

	d1, hit1, err := cache.Extract(context.Background(), Input{Body: raw, DocumentURL: "https://a.example.org/app/", ContentType: "text/html"}, DefaultOptions())
	if err != nil || hit1 {
		t.Fatalf("first call hit=%v err=%v", hit1, err)
	}
	d2, hit2, err := cache.Extract(context.Background(), Input{Body: raw, DocumentURL: "https://a.example.org/app/", ContentType: "text/html"}, DefaultOptions())
	if err != nil || !hit2 {
		t.Fatalf("second call should hit cache: hit=%v err=%v", hit2, err)
	}
	b1, _ := d1.MarshalCanonical()
	b2, _ := d2.MarshalCanonical()
	if !bytes.Equal(b1, b2) {
		t.Fatal("canonical JSON output is not byte-identical across repeated parses")
	}

	// Same exact bytes under a different DocumentURL must NOT reuse cached resolved URLs.
	d3, hit3, err := cache.Extract(context.Background(), Input{Body: raw, DocumentURL: "https://b.example.org/sub/", ContentType: "text/html"}, DefaultOptions())
	if err != nil || hit3 {
		t.Fatalf("different URL should miss cache: hit=%v err=%v", hit3, err)
	}
	if len(d1.Relationships) != 1 || d1.Relationships[0].TargetURL != "https://a.example.org/app/docs/v2" {
		t.Fatalf("d1 target = %+v", d1.Relationships)
	}
	if len(d3.Relationships) != 1 || d3.Relationships[0].TargetURL != "https://b.example.org/sub/docs/v2" {
		t.Fatalf("d3 target leaked d1 base URL: %+v", d3.Relationships)
	}

	// The same bytes converted from another encoding must NOT come back without its name.
	d4, hit4, err := cache.Extract(context.Background(), Input{Body: raw, DocumentURL: "https://a.example.org/app/", ContentType: "text/html", Charset: "gbk"}, DefaultOptions())
	if err != nil || hit4 || d4.Input.Charset != "gbk" {
		t.Fatalf("a converted page: hit=%v charset=%q err=%v", hit4, d4.Input.Charset, err)
	}
	stats := cache.Stats()
	if stats.Hits != 1 || stats.Misses != 3 || stats.Entries != 3 {
		t.Fatalf("unexpected cache stats: %+v", stats)
	}
}
