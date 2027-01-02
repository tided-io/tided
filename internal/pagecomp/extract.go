package pagecomp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/net/html"

	"github.com/tided-io/tided/internal/weburl"
)

var allowlistedAttrs = map[string]bool{
	"id":              true,
	"name":            true,
	"type":            true,
	"role":            true,
	"href":            true,
	"src":             true,
	"action":          true,
	"method":          true,
	"form":            true,
	"formaction":      true,
	"for":             true,
	"rel":             true,
	"target":          true,
	"autocomplete":    true,
	"disabled":        true,
	"hidden":          true,
	"inert":           true,
	"sandbox":         true,
	"title":           true,
	"alt":             true,
	"lang":            true,
	"aria-label":      true,
	"aria-labelledby": true,
	"aria-hidden":     true,
	"class":           true,
}

var metaOnlyAttrs = map[string]bool{
	"content":    true,
	"http-equiv": true,
	"charset":    true,
	"property":   true,
}

var landmarkTags = map[string]bool{
	"main": true, "nav": true, "header": true, "footer": true,
	"aside": true, "section": true, "article": true, "search": true,
}

var headingTags = map[string]bool{
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
}

var containerTags = map[string]bool{
	"html": true, "head": true, "body": true,
	"div": true, "p": true, "figure": true, "figcaption": true,
	"details": true, "summary": true, "dialog": true, "blockquote": true,
	"pre": true, "dl": true, "dt": true, "dd": true, "address": true,
	"fieldset": true, "legend": true, "form": true,
}

var controlTags = map[string]bool{
	"input": true, "textarea": true, "select": true, "button": true, "label": true,
}

var mediaTags = map[string]bool{
	"img": true, "picture": true, "source": true, "video": true, "audio": true,
}

var frameTags = map[string]bool{
	"iframe": true, "frame": true,
}

var inlinePhrasingTags = map[string]bool{
	"span": true, "b": true, "strong": true, "i": true, "em": true,
	"u": true, "s": true, "small": true, "mark": true, "code": true,
	"kbd": true, "samp": true, "var": true, "sub": true, "sup": true,
	"abbr": true, "cite": true, "q": true, "time": true, "data": true,
	"bdi": true, "bdo": true, "wbr": true, "del": true, "ins": true,
	"font": true, "big": true, "tt": true, "br": true, "a": true,
}

// Extract parses exact retained HTML bytes into a deterministic tided.page-components/v1 Document.
// Context cancellation returns ctx.Err() directly rather than a partial or fabricated result.
func Extract(ctx context.Context, in Input, opts Options) (Document, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	opts = opts.normalized()
	mods := opts.effectiveModules()
	rep := strings.TrimSpace(in.Representation)
	if rep == "" {
		rep = RepRawHTML
	}
	ct := normalizeContentType(in.ContentType)
	modCov := func(enabled bool) string {
		if enabled {
			return CoverageComplete
		}
		return CoverageNotRequested
	}
	doc := Document{
		Schema: SchemaVersion,
		Extractor: ExtractorInfo{
			Name:               ExtractorName,
			Version:            ExtractorVersion,
			Parser:             ParserName,
			Modules:            mods,
			StaticScriptSyntax: mods.ScriptSyntax,
			Budgets:            opts.Budgets,
		},
		Input: InputInfo{
			DocumentURL:    strings.TrimSpace(in.DocumentURL),
			Representation: rep,
			ContentType:    ct,
			Charset:        in.Charset,
			Bytes:          len(in.Body),
			SHA256:         sha256Hex(in.Body),
		},
		Coverage: Coverage{
			Status:        CoverageComplete,
			HTMLTree:      CoverageComplete,
			TextRuns:      modCov(mods.Text),
			Controls:      modCov(mods.Controls),
			Links:         modCov(mods.Links),
			Media:         modCov(mods.Media),
			Scripts:       modCov(mods.Scripts),
			ScriptSyntax:  modCov(mods.ScriptSyntax),
			Frames:        modCov(mods.Frames),
			LimitsReached: []string{},
			Reasons:       []string{},
		},
		Components:    []Component{},
		Relationships: []Relationship{},
		Controls:      []Control{},
		Frames:        []Frame{},
		Scripts:       []Script{},
		Tables:        []Table{},
		Media:         []Media{},
	}

	if ct != "" && !isHTMLContentType(ct) {
		doc.Coverage.Status = CoverageUnsupported
		doc.Coverage.HTMLTree = CoverageUnsupported
		doc.Coverage.TextRuns = CoverageUnsupported
		doc.Coverage.Controls = CoverageUnsupported
		doc.Coverage.Links = CoverageUnsupported
		doc.Coverage.Media = CoverageUnsupported
		doc.Coverage.Scripts = CoverageUnsupported
		doc.Coverage.ScriptSyntax = CoverageUnsupported
		doc.Coverage.Frames = CoverageUnsupported
		doc.Coverage.Reasons = append(doc.Coverage.Reasons, "non_html_content_type")
		return doc, nil
	}

	body := in.Body
	if len(body) > opts.Budgets.MaxInputBytes {
		doc.Coverage.LimitsReached = append(doc.Coverage.LimitsReached, "max_input_bytes")
		doc.Coverage.Reasons = append(doc.Coverage.Reasons, fmt.Sprintf("input %d bytes exceeds max_input_bytes %d", len(body), opts.Budgets.MaxInputBytes))
		markAllPartial(&doc.Coverage)
		return doc, nil
	}

	tokIdx, err := scanRawTokens(ctx, body, opts.Budgets.MaxTokens)
	if err != nil {
		return Document{}, err
	}
	doc.Coverage.Stats.TokensScanned = tokIdx.tokens
	if tokIdx.limitHit {
		addLimit(&doc.Coverage, "max_tokens", "token scan reached max_tokens budget")
	}

	root, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return Document{}, fmt.Errorf("parse html: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}

	baseURL := resolveEffectiveBaseURL(in.DocumentURL, root)
	if baseURL != nil {
		doc.Input.EffectiveBaseURL = baseURL.String()
	}

	ex := &extractor{
		ctx:              ctx,
		opts:             opts,
		mods:             mods,
		tokIdx:           tokIdx,
		baseURL:          baseURL,
		doc:              &doc,
		idToFormCompIDs:  map[string][]string{},
		idToCtrlCompIDs:  map[string][]string{},
		compIndexByID:    map[string]int{},
		textNodeSpans:    map[*html.Node]*Span{},
		pendingFormLinks: []pendingFormLink{},
		pendingLabels:    []pendingLabelLink{},
	}
	if err := ex.run(root); err != nil {
		return Document{}, err
	}
	ex.resolveCrossReferences()
	ex.finalizeCoverage()
	return doc, nil
}

type pendingFormLink struct {
	controlIdx  int
	componentID string
	targetID    string
}

type pendingLabelLink struct {
	labelCompID string
	labelText   string
	forID       string
}

type extractor struct {
	ctx              context.Context
	opts             Options
	mods             ModuleSelection
	tokIdx           *tokenIndex
	baseURL          *url.URL
	doc              *Document
	nextID           int
	textBytesEmitted int
	tableCellsUsed   int

	idToFormCompIDs  map[string][]string
	idToCtrlCompIDs  map[string][]string
	ctrlIdxByCompID  map[string]int
	compIndexByID    map[string]int
	textNodeSpans    map[*html.Node]*Span
	pendingFormLinks []pendingFormLink
	pendingLabels    []pendingLabelLink
}

func (e *extractor) run(root *html.Node) error {
	e.ctrlIdxByCompID = make(map[string]int)
	rootID := e.emitComponent(Component{
		Kind: "document",
		Tag:  "#document",
	})
	return e.walk(root, walkState{
		parentCompID: rootID,
		depth:        0,
	})
}

type walkState struct {
	parentCompID     string
	enclosingSpan    *Span
	enclosingFormID  string
	enclosingLabelID string
	enclosingLabelTx string
	enclosingFigCap  string
	inert            bool
	hidden           bool
	disabled         bool
	depth            int
}

func (e *extractor) emitComponent(c Component) string {
	id := fmt.Sprintf("c%d", e.nextID)
	c.ID = id
	c.Order = e.nextID
	e.nextID++
	e.compIndexByID[id] = len(e.doc.Components)
	e.doc.Components = append(e.doc.Components, c)
	e.doc.Coverage.Stats.ComponentsEmitted++
	return id
}

func (e *extractor) addRelationship(r Relationship) {
	if len(e.doc.Relationships) >= e.opts.Budgets.MaxRelationships {
		addLimit(&e.doc.Coverage, "max_relationships", "relationship count reached max_relationships budget")
		return
	}
	e.doc.Relationships = append(e.doc.Relationships, r)
}

func (e *extractor) walk(n *html.Node, st walkState) error {
	if e.doc.Coverage.Stats.NodesVisited&255 == 0 {
		if err := e.ctx.Err(); err != nil {
			return err
		}
	}
	if e.doc.Coverage.Stats.NodesVisited >= e.opts.Budgets.MaxNodes {
		addLimit(&e.doc.Coverage, "max_nodes", "DOM traversal reached max_nodes budget")
		return nil
	}
	e.doc.Coverage.Stats.NodesVisited++
	if st.depth > e.doc.Coverage.Stats.MaxDepthSeen {
		e.doc.Coverage.Stats.MaxDepthSeen = st.depth
	}
	if st.depth > e.opts.Budgets.MaxDepth {
		addLimit(&e.doc.Coverage, "max_depth", "DOM traversal reached max_depth budget")
		return nil
	}

	if n.Type == html.DocumentNode {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if err := e.walk(c, walkState{parentCompID: st.parentCompID, depth: st.depth + 1}); err != nil {
				return err
			}
		}
		return nil
	}
	if n.Type != html.ElementNode {
		return nil
	}

	tag := strings.ToLower(n.Data)
	sp, matched := e.tokIdx.matchStartTag(tag, n.Attr)
	inferred := !matched
	repairReason := ""
	if inferred {
		e.doc.Coverage.Stats.InferredNodes++
		if tag == "html" || tag == "head" || tag == "body" || tag == "tbody" || tag == "colgroup" {
			repairReason = "implicit_element"
		} else {
			repairReason = "tree_builder_repair"
			e.doc.Coverage.Stats.ParseRepairs++
		}
		if st.enclosingSpan != nil {
			sp = &Span{
				ByteStart: st.enclosingSpan.ByteStart,
				ByteEnd:   st.enclosingSpan.ByteEnd,
				SHA256:    st.enclosingSpan.SHA256,
				Precision: PrecisionEnclosingFallback,
			}
		}
	}

	nextInert := st.inert || tag == "template" || tag == "noscript" || hasAttr(n, "inert")
	nextHidden := st.hidden || hasAttr(n, "hidden") || strings.EqualFold(attrVal(n, "aria-hidden"), "true") ||
		(tag == "input" && strings.EqualFold(attrVal(n, "type"), "hidden"))
	nextDisabled := st.disabled || hasAttr(n, "disabled")
	nextEnclosingSpan := st.enclosingSpan
	if matched && sp != nil {
		nextEnclosingSpan = sp
	}

	// Inline phrasing wrappers (other than <a>) do not emit separate structural components;
	// their text is collected on their owning structural parent, while we still walk their
	// descendants in case they contain nested structural elements (controls, links, images, etc.).
	if inlinePhrasingTags[tag] && tag != "a" {
		childState := st
		childState.inert = nextInert
		childState.hidden = nextHidden
		childState.disabled = nextDisabled
		childState.enclosingSpan = nextEnclosingSpan
		childState.depth = st.depth + 1
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if err := e.walk(c, childState); err != nil {
				return err
			}
		}
		return nil
	}

	kind := classifyTag(tag)
	if kind == "" {
		// Non-structural pass-through tag (e.g., thead, tbody, tr, td, optgroup, option, map, etc.).
		// Record inferred tbody/repair stats already tracked above and continue walking children.
		childState := st
		childState.inert = nextInert
		childState.hidden = nextHidden
		childState.disabled = nextDisabled
		childState.enclosingSpan = nextEnclosingSpan
		childState.depth = st.depth + 1
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if err := e.walk(c, childState); err != nil {
				return err
			}
		}
		return nil
	}

	if len(e.doc.Components) >= e.opts.Budgets.MaxComponents {
		addLimit(&e.doc.Coverage, "max_components", "component count reached max_components budget")
		return nil
	}

	attrs := filterAttrs(tag, n.Attr)
	comp := Component{
		ParentID:       st.parentCompID,
		Kind:           kind,
		Tag:            tag,
		Inert:          nextInert,
		HiddenDeclared: nextHidden,
		Inferred:       inferred,
		RepairReason:   repairReason,
		Attrs:          attrs,
		Span:           sp,
	}

	// Collect bounded inline text runs on text-bearing structural nodes (never crossing into
	// child structural blocks, scripts, styles, or redacted textarea contents).
	if e.mods.Text && shouldCollectInlineText(tag) {
		runs, joined := e.collectInlineText(n, tag, nextEnclosingSpan)
		comp.Text = joined
		comp.TextRuns = runs
	}

	compID := e.emitComponent(comp)

	// Child traversal state.
	childState := st
	childState.parentCompID = compID
	childState.enclosingSpan = nextEnclosingSpan
	childState.inert = nextInert
	childState.hidden = nextHidden
	childState.disabled = nextDisabled
	childState.depth = st.depth + 1

	switch tag {
	case "form":
		childState.enclosingFormID = compID
		if id := strings.TrimSpace(attrVal(n, "id")); id != "" {
			e.idToFormCompIDs[id] = append(e.idToFormCompIDs[id], compID)
		}
		if rawAction := strings.TrimSpace(attrVal(n, "action")); rawAction != "" {
			resolved, basis := e.resolve(rawAction)
			e.addRelationship(Relationship{
				Kind:      "resource_ref",
				FromID:    compID,
				Attr:      "action",
				RawRef:    rawAction,
				TargetURL: resolved,
				Basis:     basis,
			})
		}

	case "figure":
		if capText := findFigCaptionText(n); capText != "" {
			childState.enclosingFigCap = capText
		}

	case "a", "area":
		if e.mods.Links {
			if rawHref := strings.TrimSpace(attrVal(n, "href")); rawHref != "" {
				resolved, basis := e.resolve(rawHref)
				e.addRelationship(Relationship{
					Kind:      "resource_ref",
					FromID:    compID,
					Attr:      "href",
					RawRef:    rawHref,
					TargetURL: resolved,
					Basis:     basis,
				})
			}
		}

	case "link":
		if e.mods.Links {
			if rawHref := strings.TrimSpace(attrVal(n, "href")); rawHref != "" {
				resolved, basis := e.resolve(rawHref)
				e.addRelationship(Relationship{
					Kind:      "resource_ref",
					FromID:    compID,
					Attr:      "href",
					RawRef:    rawHref,
					TargetURL: resolved,
					Basis:     basis,
				})
			}
		}

	case "label":
		if e.mods.Controls {
			labelText := comp.Text
			if labelText == "" {
				labelText = normalizeInlineWhitespace(visibleElementText(n))
			}
			forAttr := strings.TrimSpace(attrVal(n, "for"))
			if forAttr != "" {
				e.pendingLabels = append(e.pendingLabels, pendingLabelLink{
					labelCompID: compID,
					labelText:   labelText,
					forID:       forAttr,
				})
			} else {
				childState.enclosingLabelID = compID
				childState.enclosingLabelTx = labelText
			}
		}

	case "input", "textarea", "select", "button":
		if e.mods.Controls {
			e.indexControl(n, tag, compID, st, nextInert, nextHidden, nextDisabled)
		}

	case "iframe", "frame":
		if e.mods.Frames {
			rawSrc := strings.TrimSpace(attrVal(n, "src"))
			resolved, basis := "", ""
			if rawSrc != "" {
				resolved, basis = e.resolve(rawSrc)
				e.addRelationship(Relationship{
					Kind:      "resource_ref",
					FromID:    compID,
					Attr:      "src",
					RawRef:    rawSrc,
					TargetURL: resolved,
					Basis:     basis,
				})
			}
			e.doc.Frames = append(e.doc.Frames, Frame{
				ComponentID:     compID,
				Tag:             tag,
				SrcRaw:          rawSrc,
				SrcResolved:     resolved,
				Name:            strings.TrimSpace(attrVal(n, "name")),
				Title:           strings.TrimSpace(attrVal(n, "title")),
				Sandbox:         strings.TrimSpace(attrVal(n, "sandbox")),
				HiddenDeclared:  nextHidden,
				Inert:           nextInert,
				ContentCoverage: "unavailable_static_html",
			})
			if e.doc.Coverage.Frames == CoverageComplete {
				e.doc.Coverage.Frames = CoveragePartial
			}
		}

	case "img", "source", "video", "audio":
		if e.mods.Media {
			rawSrc := strings.TrimSpace(attrVal(n, "src"))
			if rawSrc == "" && tag == "source" {
				rawSrc = firstSrcsetURL(attrVal(n, "srcset"))
			}
			resolved := ""
			if rawSrc != "" {
				var basis string
				resolved, basis = e.resolve(rawSrc)
				e.addRelationship(Relationship{
					Kind:      "resource_ref",
					FromID:    compID,
					Attr:      "src",
					RawRef:    rawSrc,
					TargetURL: resolved,
					Basis:     basis,
				})
			}
			e.doc.Media = append(e.doc.Media, Media{
				ComponentID:    compID,
				Tag:            tag,
				SrcRaw:         rawSrc,
				SrcResolved:    resolved,
				Alt:            normalizeInlineWhitespace(attrVal(n, "alt")),
				Caption:        st.enclosingFigCap,
				HiddenDeclared: nextHidden,
				Inert:          nextInert,
			})
		}

	case "script":
		if e.mods.Scripts {
			if err := e.indexScript(n, compID, nextInert); err != nil {
				return err
			}
		}
		return nil // Do not walk text children of <script> as HTML elements.

	case "style":
		return nil // Do not walk CSS text as HTML elements.

	case "table":
		if e.mods.Tables {
			e.indexTable(n, compID)
		}
	}

	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if err := e.walk(c, childState); err != nil {
			return err
		}
	}
	return nil
}

func (e *extractor) indexControl(n *html.Node, tag, compID string, st walkState, inert, hidden, disabled bool) {
	id := strings.TrimSpace(attrVal(n, "id"))
	ctrlType := strings.ToLower(strings.TrimSpace(attrVal(n, "type")))
	if tag == "input" && ctrlType == "" {
		ctrlType = "text"
	}
	if tag == "button" && ctrlType == "" {
		ctrlType = "submit"
	}
	valueRedacted := false
	switch tag {
	case "input":
		if v, ok := getAttr(n, "value"); ok && v != "" {
			valueRedacted = true
		}
	case "textarea":
		if rawText := directTextContent(n); strings.TrimSpace(rawText) != "" {
			valueRedacted = true
		}
	case "select":
		if selectHasOptionValue(n) {
			valueRedacted = true
		}
	}

	formAssoc := "none"
	formID := ""
	formAttr := strings.TrimSpace(attrVal(n, "form"))
	if formAttr != "" {
		formAssoc = "unresolved_form_attribute"
	} else if st.enclosingFormID != "" {
		formAssoc = "ancestor_form"
		formID = st.enclosingFormID
		e.addRelationship(Relationship{
			Kind:   "form_owns_control",
			FromID: formID,
			ToID:   compID,
			Basis:  "structural_ancestor",
		})
	}

	formActionRaw := strings.TrimSpace(attrVal(n, "formaction"))
	formActionURL := ""
	if formActionRaw != "" {
		var basis string
		formActionURL, basis = e.resolve(formActionRaw)
		e.addRelationship(Relationship{
			Kind:      "resource_ref",
			FromID:    compID,
			Attr:      "formaction",
			RawRef:    formActionRaw,
			TargetURL: formActionURL,
			Basis:     basis,
		})
	}

	ctrl := Control{
		ComponentID:     compID,
		FormID:          formID,
		FormAssociation: formAssoc,
		Tag:             tag,
		Type:            ctrlType,
		Name:            strings.TrimSpace(attrVal(n, "name")),
		ID:              id,
		Autocomplete:    strings.TrimSpace(attrVal(n, "autocomplete")),
		Disabled:        disabled,
		HiddenDeclared:  hidden,
		Inert:           inert,
		ValueRedacted:   valueRedacted,
		FormActionRaw:   formActionRaw,
		FormActionURL:   formActionURL,
	}
	if st.enclosingLabelID != "" {
		ctrl.LabelIDs = append(ctrl.LabelIDs, st.enclosingLabelID)
		ctrl.LabelText = st.enclosingLabelTx
		e.addRelationship(Relationship{
			Kind:   "label_for_control",
			FromID: st.enclosingLabelID,
			ToID:   compID,
			Basis:  "enclosing_label",
		})
	}

	idx := len(e.doc.Controls)
	e.doc.Controls = append(e.doc.Controls, ctrl)
	e.ctrlIdxByCompID[compID] = idx
	if id != "" {
		e.idToCtrlCompIDs[id] = append(e.idToCtrlCompIDs[id], compID)
	}
	if formAttr != "" {
		e.pendingFormLinks = append(e.pendingFormLinks, pendingFormLink{
			controlIdx:  idx,
			componentID: compID,
			targetID:    formAttr,
		})
	}
}

func (e *extractor) indexScript(n *html.Node, compID string, inert bool) error {
	rawSrc := strings.TrimSpace(attrVal(n, "src"))
	declaredType := strings.ToLower(strings.TrimSpace(attrVal(n, "type")))
	inline := rawSrc == ""
	resolved := ""
	if !inline {
		var basis string
		resolved, basis = e.resolve(rawSrc)
		e.addRelationship(Relationship{
			Kind:      "resource_ref",
			FromID:    compID,
			Attr:      "src",
			RawRef:    rawSrc,
			TargetURL: resolved,
			Basis:     basis,
		})
	}

	kind := classifyScriptKind(declaredType)
	rawBody := []byte(directTextContent(n))
	bodyBytes := len(rawBody)
	bodySHA := ""
	if bodyBytes > 0 {
		bodySHA = sha256Hex(rawBody)
	}

	sc := Script{
		ComponentID:  compID,
		Inline:       inline,
		DeclaredType: declaredType,
		Kind:         kind,
		SrcRaw:       rawSrc,
		SrcResolved:  resolved,
		BodyBytes:    bodyBytes,
		BodySHA256:   bodySHA,
		Inert:        inert,
	}

	if inline && kind == "data_block" && isJSONScriptType(declaredType) {
		valid := json.Valid(rawBody)
		sc.JSONValid = &valid
		if e.opts.StaticScriptSyntax {
			sc.StaticSyntax = &ScriptSyntax{Status: "not_applicable_data_block"}
		}
	} else if !inline {
		if e.opts.StaticScriptSyntax {
			sc.StaticSyntax = &ScriptSyntax{Status: "unavailable_external_body"}
		}
	} else if kind == "javascript" && e.opts.StaticScriptSyntax {
		syn, err := AnalyzeScriptSyntax(e.ctx, rawBody, e.opts.Budgets.MaxScriptBytes)
		if err != nil {
			return err
		}
		sc.StaticSyntax = syn
		if syn.Truncated {
			addLimit(&e.doc.Coverage, "max_script_bytes", "inline script exceeded max_script_bytes lexical scan cap")
			e.doc.Coverage.ScriptSyntax = CoveragePartial
		}
	} else if e.opts.StaticScriptSyntax {
		sc.StaticSyntax = &ScriptSyntax{Status: "not_applicable"}
	}

	e.doc.Scripts = append(e.doc.Scripts, sc)
	return nil
}

func (e *extractor) indexTable(tableNode *html.Node, compID string) {
	tbl := Table{ComponentID: compID}
	var walkTbl func(*html.Node)
	walkTbl = func(n *html.Node) {
		if n != tableNode && n.Type == html.ElementNode && strings.EqualFold(n.Data, "table") {
			// Do not merge nested tables into the outer table's rows.
			return
		}
		if n.Type == html.ElementNode {
			switch strings.ToLower(n.Data) {
			case "caption":
				if tbl.Caption == "" {
					tbl.Caption = normalizeInlineWhitespace(visibleElementText(n))
				}
				return
			case "tr":
				var row []string
				allTH := true
				hasCell := false
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					if c.Type != html.ElementNode {
						continue
					}
					ctag := strings.ToLower(c.Data)
					if ctag != "th" && ctag != "td" {
						continue
					}
					hasCell = true
					if ctag != "th" {
						allTH = false
					}
					if e.tableCellsUsed >= e.opts.Budgets.MaxTableCells {
						tbl.Truncated = true
						addLimit(&e.doc.Coverage, "max_table_cells", "table extraction reached max_table_cells budget")
						return
					}
					e.tableCellsUsed++
					row = append(row, normalizeInlineWhitespace(visibleElementText(c)))
				}
				if hasCell {
					if allTH && len(tbl.Headers) == 0 && len(tbl.Rows) == 0 {
						tbl.Headers = row
					} else {
						tbl.Rows = append(tbl.Rows, row)
					}
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkTbl(c)
		}
	}
	walkTbl(tableNode)
	e.doc.Tables = append(e.doc.Tables, tbl)
}

func (e *extractor) resolveCrossReferences() {
	for _, pf := range e.pendingFormLinks {
		targets := e.idToFormCompIDs[pf.targetID]
		if len(targets) == 0 {
			continue
		}
		ambiguous := len(targets) > 1
		e.doc.Controls[pf.controlIdx].FormID = targets[0]
		if ambiguous {
			e.doc.Controls[pf.controlIdx].FormAssociation = "ambiguous_form_attribute"
		} else {
			e.doc.Controls[pf.controlIdx].FormAssociation = "form_attribute"
		}
		for _, fid := range targets {
			e.addRelationship(Relationship{
				Kind:      "form_owns_control",
				FromID:    fid,
				ToID:      pf.componentID,
				Attr:      "form",
				Basis:     "html_form_attribute",
				Ambiguous: ambiguous,
			})
		}
	}

	for _, pl := range e.pendingLabels {
		targets := e.idToCtrlCompIDs[pl.forID]
		if len(targets) == 0 {
			continue
		}
		ambiguous := len(targets) > 1
		for _, cid := range targets {
			e.addRelationship(Relationship{
				Kind:      "label_for_control",
				FromID:    pl.labelCompID,
				ToID:      cid,
				Attr:      "for",
				Basis:     "html_for_attribute",
				Ambiguous: ambiguous,
			})
			if idx, ok := e.ctrlIdxByCompID[cid]; ok {
				e.doc.Controls[idx].LabelIDs = append(e.doc.Controls[idx].LabelIDs, pl.labelCompID)
				if e.doc.Controls[idx].LabelText == "" {
					e.doc.Controls[idx].LabelText = pl.labelText
				} else if pl.labelText != "" {
					e.doc.Controls[idx].LabelText += " " + pl.labelText
				}
			}
		}
	}
}

func (e *extractor) finalizeCoverage() {
	if len(e.doc.Coverage.LimitsReached) > 0 {
		e.doc.Coverage.Status = CoveragePartial
		e.doc.Coverage.HTMLTree = CoveragePartial
		if e.doc.Coverage.TextRuns == CoverageComplete {
			e.doc.Coverage.TextRuns = CoveragePartial
		}
		if e.doc.Coverage.Controls == CoverageComplete {
			e.doc.Coverage.Controls = CoveragePartial
		}
		if e.doc.Coverage.Links == CoverageComplete {
			e.doc.Coverage.Links = CoveragePartial
		}
		if e.doc.Coverage.Media == CoverageComplete {
			e.doc.Coverage.Media = CoveragePartial
		}
		if e.doc.Coverage.Scripts == CoverageComplete {
			e.doc.Coverage.Scripts = CoveragePartial
		}
		if e.doc.Coverage.ScriptSyntax == CoverageComplete {
			e.doc.Coverage.ScriptSyntax = CoveragePartial
		}
		if e.doc.Coverage.Frames == CoverageComplete {
			e.doc.Coverage.Frames = CoveragePartial
		}
	}
	if len(e.doc.Frames) > 0 && e.doc.Coverage.Status == CoverageComplete {
		e.doc.Coverage.Reasons = append(e.doc.Coverage.Reasons, "child_frame_contents_unavailable_in_single_html")
	}
	sort.Strings(e.doc.Coverage.LimitsReached)
}

func (e *extractor) collectInlineText(owner *html.Node, ownerTag string, ownerSpan *Span) ([]TextRun, string) {
	var runs []TextRun
	var rawJoined strings.Builder

	var walkInline func(*html.Node, string, *Span)
	walkInline = func(n *html.Node, parentTag string, parentSpan *Span) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			switch c.Type {
			case html.TextNode:
				if ownerTag == "textarea" {
					// Never retain entered/default textarea values.
					continue
				}
				rawJoined.WriteString(c.Data)
				txt := normalizeInlineWhitespace(c.Data)
				if txt == "" {
					continue
				}
				if e.textBytesEmitted+len(txt) > e.opts.Budgets.MaxTextBytes {
					addLimit(&e.doc.Coverage, "max_text_bytes", "text extraction reached max_text_bytes budget")
					return
				}
				e.textBytesEmitted += len(txt)
				sp, cached := e.textNodeSpans[c]
				if !cached {
					sp = e.tokIdx.matchText(c.Data, parentTag, parentSpan)
					e.textNodeSpans[c] = sp
				}
				runs = append(runs, TextRun{Text: txt, Span: sp})
			case html.ElementNode:
				ctag := strings.ToLower(c.Data)
				if ctag == "br" {
					rawJoined.WriteByte(' ')
					continue
				}
				// Recurse into pure inline phrasing wrappers (and inline <a> inside headings/paragraphs/labels)
				// without merging across structural siblings (div, aside, nav, footer, section, table, script, etc.).
				if inlinePhrasingTags[ctag] {
					if ctag == "a" && ownerTag == "a" {
						continue
					}
					walkInline(c, ctag, parentSpan)
				}
			}
		}
	}
	walkInline(owner, ownerTag, ownerSpan)
	return runs, normalizeInlineWhitespace(rawJoined.String())
}

func shouldCollectInlineText(tag string) bool {
	if headingTags[tag] {
		return true
	}
	switch tag {
	case "p", "li", "a", "button", "label", "figcaption", "summary", "legend",
		"blockquote", "pre", "dt", "dd", "title", "div", "section", "article",
		"nav", "aside", "footer", "header", "main", "noscript":
		return true
	}
	return false
}

func classifyTag(tag string) string {
	switch {
	case landmarkTags[tag]:
		return "landmark"
	case headingTags[tag]:
		return "heading"
	case containerTags[tag]:
		return "container"
	case tag == "ul" || tag == "ol":
		return "list"
	case tag == "li":
		return "list_item"
	case tag == "table":
		return "table"
	case tag == "a" || tag == "area":
		return "link"
	case controlTags[tag]:
		return "control"
	case frameTags[tag]:
		return "frame"
	case mediaTags[tag]:
		return "media"
	case tag == "script":
		return "script"
	case tag == "style":
		return "style"
	case tag == "meta" || tag == "title" || tag == "base" || tag == "link":
		return "meta"
	case tag == "template" || tag == "noscript":
		return "inert"
	default:
		return ""
	}
}

// ScriptKind classifies a <script> element by its type attribute as written: "javascript" for a
// type a browser runs, "data_block" for data the page only holds (JSON, JSON-LD, an import map,
// speculation rules) and "other" for any other type, which a browser does not run either.
func ScriptKind(typeAttr string) string {
	return classifyScriptKind(strings.ToLower(strings.TrimSpace(typeAttr)))
}

func classifyScriptKind(declaredType string) string {
	switch declaredType {
	case "", "module",
		// The JavaScript media types of the MIME Sniffing standard. The HTML standard asks for one
		// of them as it stands: with a parameter behind it a type names data.
		"application/ecmascript", "application/javascript", "application/x-ecmascript",
		"application/x-javascript", "text/ecmascript", "text/javascript", "text/javascript1.0",
		"text/javascript1.1", "text/javascript1.2", "text/javascript1.3", "text/javascript1.4",
		"text/javascript1.5", "text/jscript", "text/livescript", "text/x-ecmascript",
		"text/x-javascript":
		return "javascript"
	case "application/json", "application/ld+json", "importmap", "speculationrules":
		return "data_block"
	default:
		if strings.HasSuffix(declaredType, "+json") {
			return "data_block"
		}
		return "other"
	}
}

func isJSONScriptType(declaredType string) bool {
	return declaredType == "application/json" || declaredType == "application/ld+json" ||
		declaredType == "importmap" || declaredType == "speculationrules" ||
		strings.HasSuffix(declaredType, "+json")
}

func filterAttrs(tag string, attrs []html.Attribute) map[string]string {
	var out map[string]string
	for _, a := range attrs {
		k := strings.ToLower(a.Key)
		allowed := allowlistedAttrs[k] || (tag == "meta" && metaOnlyAttrs[k])
		if !allowed {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		v := a.Val
		if len(v) > 512 {
			v = v[:512]
		}
		out[k] = v
	}
	return out
}

func getAttr(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val, true
		}
	}
	return "", false
}

func attrVal(n *html.Node, key string) string {
	v, _ := getAttr(n, key)
	return v
}

func hasAttr(n *html.Node, key string) bool {
	_, ok := getAttr(n, key)
	return ok
}

func directTextContent(n *html.Node) string {
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.TextNode {
			b.WriteString(c.Data)
		}
	}
	return b.String()
}

func selectHasOptionValue(n *html.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			if strings.EqualFold(c.Data, "option") {
				if v, ok := getAttr(c, "value"); ok && v != "" {
					return true
				}
			}
			if selectHasOptionValue(c) {
				return true
			}
		}
	}
	return false
}

func visibleElementText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.ElementNode {
			tag := strings.ToLower(cur.Data)
			switch tag {
			case "script", "style", "template", "noscript", "textarea":
				return
			case "br":
				b.WriteByte(' ')
				return
			}
		}
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func findFigCaptionText(fig *html.Node) string {
	for c := fig.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && strings.EqualFold(c.Data, "figcaption") {
			return normalizeInlineWhitespace(visibleElementText(c))
		}
	}
	return ""
}

func firstSrcsetURL(srcset string) string {
	for _, part := range strings.Split(srcset, ",") {
		fields := strings.Fields(strings.TrimSpace(part))
		if len(fields) > 0 {
			return fields[0]
		}
	}
	return ""
}

func normalizeContentType(ct string) string {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct
}

func isHTMLContentType(ct string) bool {
	return ct == "text/html" || ct == "application/xhtml+xml" || strings.Contains(ct, "html")
}

func resolveEffectiveBaseURL(documentURL string, doc *html.Node) *url.URL {
	var base *url.URL
	if trimmed := strings.TrimSpace(documentURL); trimmed != "" {
		if u, err := url.Parse(trimmed); err == nil && isWebScheme(u.Scheme) && u.Host != "" {
			base = u
		}
	}
	if docBase := findBaseHref(doc); docBase != "" {
		if ref, err := url.Parse(docBase); err == nil {
			if base != nil {
				res := base.ResolveReference(ref)
				if isWebScheme(res.Scheme) && res.Host != "" {
					base = res
				}
			} else if isWebScheme(ref.Scheme) && ref.Host != "" {
				base = ref
			}
		}
	}
	return base
}

func findBaseHref(n *html.Node) string {
	if n.Type == html.ElementNode && strings.EqualFold(n.Data, "base") {
		if href, ok := getAttr(n, "href"); ok {
			return strings.TrimSpace(href)
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if href := findBaseHref(c); href != "" {
			return href
		}
	}
	return ""
}

func isWebScheme(scheme string) bool {
	s := strings.ToLower(scheme)
	return s == "http" || s == "https"
}

// resolve returns the address a reference of the page leads to, and how it was found.
func (e *extractor) resolve(ref string) (string, string) {
	return resolveRef(weburl.LinkQuery(ref, e.doc.Input.Charset), e.baseURL)
}

func resolveRef(rawRef string, base *url.URL) (string, string) {
	trimmed := strings.TrimSpace(rawRef)
	if trimmed == "" {
		return "", "empty"
	}
	ref, err := url.Parse(trimmed)
	if err != nil {
		return "", "invalid_url"
	}
	if ref.Scheme != "" && !isWebScheme(ref.Scheme) {
		return "", "non_http_scheme"
	}
	if base != nil {
		res := base.ResolveReference(ref)
		if isWebScheme(res.Scheme) && res.Host != "" {
			res.Scheme = strings.ToLower(res.Scheme)
			res.Host = strings.ToLower(res.Host)
			return res.String(), "resolved_against_base_url"
		}
	}
	if isWebScheme(ref.Scheme) && ref.Host != "" {
		cp := *ref
		cp.Scheme = strings.ToLower(cp.Scheme)
		cp.Host = strings.ToLower(cp.Host)
		return cp.String(), "absolute_url"
	}
	return "", "unresolved_relative_no_base"
}

func normalizeInlineWhitespace(s string) string {
	var b strings.Builder
	inSpace := true
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	return strings.TrimRight(b.String(), " ")
}

func addLimit(cov *Coverage, name, reason string) {
	for _, existing := range cov.LimitsReached {
		if existing == name {
			return
		}
	}
	cov.LimitsReached = append(cov.LimitsReached, name)
	cov.Reasons = append(cov.Reasons, reason)
}

func markAllPartial(cov *Coverage) {
	cov.Status = CoveragePartial
	cov.HTMLTree = CoveragePartial
	if cov.TextRuns == CoverageComplete {
		cov.TextRuns = CoveragePartial
	}
	if cov.Controls == CoverageComplete {
		cov.Controls = CoveragePartial
	}
	if cov.Links == CoverageComplete {
		cov.Links = CoveragePartial
	}
	if cov.Media == CoverageComplete {
		cov.Media = CoveragePartial
	}
	if cov.Scripts == CoverageComplete {
		cov.Scripts = CoveragePartial
	}
	if cov.ScriptSyntax == CoverageComplete {
		cov.ScriptSyntax = CoveragePartial
	}
	if cov.Frames == CoverageComplete {
		cov.Frames = CoveragePartial
	}
}
