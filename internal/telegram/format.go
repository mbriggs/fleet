package telegram

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

const (
	truncationSuffix      = "\n…[truncated]"
	truncationSuffixUTF16 = 13
	inlineNotifyMaxUTF16  = 100
	spaciousListItemRunes = 95
)

var telegramMarkdown = goldmark.New(
	goldmark.WithExtensions(
		extension.Strikethrough,
		extension.Table,
		extension.TaskList,
	),
)

// MarkdownToTelegramHTML converts CommonMark/GFM Markdown into valid Telegram Bot API HTML.
func MarkdownToTelegramHTML(markdown string) string {
	normalized := normalizeLineEndings(markdown)
	src := []byte(normalized)
	doc := telegramMarkdown.Parser().Parse(text.NewReader(src))

	r := &htmlRenderer{src: src}
	r.renderChildren(doc)
	rendered := r.finish()
	if rendered == "" && strings.TrimSpace(normalized) != "" {
		return escapeHTML(strings.TrimSpace(normalized))
	}
	return rendered
}

// FormatNotificationHTML renders an agent-prefixed notification as Telegram HTML without letting
// the prefix interfere with block-level Markdown or crowd multiline/long messages.
func FormatNotificationHTML(agentID *fleet.AgentID, body string) string {
	bodyHTML := MarkdownToTelegramHTML(body)
	if agentID == nil {
		return bodyHTML
	}
	prefix := "<b>[" + escapeHTML(agentID.String()) + "]</b>"
	if bodyHTML == "" {
		return prefix
	}
	if startsWithBlockElement(body, bodyHTML) ||
		strings.ContainsRune(bodyHTML, '\n') ||
		totalVisibleUTF16(tokenizeTelegramHTML(bodyHTML)) > inlineNotifyMaxUTF16 {
		return prefix + "\n" + bodyHTML
	}
	return prefix + " " + bodyHTML
}

// FormatQuestionHTML renders a fleet ask question header and Markdown body as Telegram HTML.
func FormatQuestionHTML(agentID *fleet.AgentID, body string) string {
	headerHTML := "<i>Question</i>"
	if agentID != nil {
		headerHTML = "<b>[" + escapeHTML(agentID.String()) + "]</b> · <i>Question</i>"
	}
	bodyHTML := MarkdownToTelegramHTML(body)
	if bodyHTML == "" {
		return headerHTML
	}
	return headerHTML + "\n" + bodyHTML
}

// StripTelegramHTML strips Telegram HTML tags and decodes basic entities for the plain-text fallback path.
func StripTelegramHTML(html string) string {
	var out strings.Builder
	out.Grow(len(html))
	for i := 0; i < len(html); {
		if html[i] == '<' {
			if closeIdx := strings.IndexByte(html[i:], '>'); closeIdx >= 0 {
				i += closeIdx + 1
				continue
			}
			break
		}
		if html[i] == '&' {
			if semi := strings.IndexByte(html[i:], ';'); semi > 1 && semi <= 9 {
				entity := html[i+1 : i+semi]
				if decoded, ok := decodeHTMLEntity(entity); ok {
					out.WriteByte(decoded)
					i += semi + 1
					continue
				}
			}
		}
		r, size := utf8.DecodeRuneInString(html[i:])
		out.WriteRune(r)
		i += size
	}
	return out.String()
}

func decodeHTMLEntity(entity string) (byte, bool) {
	switch entity {
	case "amp":
		return '&', true
	case "lt":
		return '<', true
	case "gt":
		return '>', true
	case "quot":
		return '"', true
	default:
		return 0, false
	}
}

// SplitTelegramHTML splits Telegram HTML into at most maxChunks chunks, each at most maxUTF16Units
// visible UTF-16 code units, preserving balanced open/close tags across every split boundary.
func SplitTelegramHTML(html string, maxUTF16Units, maxChunks int) []string {
	if maxChunks <= 0 || maxUTF16Units <= 0 {
		return nil
	}
	tokens := tokenizeTelegramHTML(html)
	if totalVisibleUTF16(tokens) <= maxUTF16Units {
		return []string{html}
	}

	var chunks []string
	var openStack []tagPair
	idx := 0

	for chunkIdx := 0; chunkIdx < maxChunks; chunkIdx++ {
		remaining := totalVisibleUTF16(tokens[idx:])
		if remaining == 0 {
			break
		}
		isLast := chunkIdx+1 == maxChunks
		truncated := isLast && remaining > maxUTF16Units
		budget := maxUTF16Units
		if truncated {
			if budget > truncationSuffixUTF16 {
				budget -= truncationSuffixUTF16
			} else {
				budget = 0
			}
		}

		var split splitPoint
		if !truncated && remaining <= maxUTF16Units {
			split = splitPoint{emitEnd: len(tokens), nextStart: len(tokens)}
		} else {
			split = chooseSplitPoint(tokens, idx, budget)
		}

		chunk := emitChunkSlice(tokens[idx:split.emitEnd], &openStack)
		if truncated {
			chunk += truncationSuffix
		}
		chunks = append(chunks, chunk)

		if truncated || split.nextStart >= len(tokens) {
			break
		}
		idx = split.nextStart
	}
	return chunks
}

func normalizeLineEndings(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

func escapeHTML(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	writeEscapedHTML(&b, text)
	return b.String()
}

func writeEscapedHTML(b *strings.Builder, text string) {
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		default:
			b.WriteByte(text[i])
		}
	}
}

func escapeAttr(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		default:
			b.WriteByte(value[i])
		}
	}
	return b.String()
}

func startsWithBlockElement(rawMarkdown, renderedHTML string) bool {
	if strings.HasPrefix(renderedHTML, "<pre") ||
		strings.HasPrefix(renderedHTML, "<blockquote") ||
		strings.HasPrefix(renderedHTML, "• ") ||
		strings.HasPrefix(renderedHTML, "☑ ") ||
		strings.HasPrefix(renderedHTML, "☐ ") ||
		strings.HasPrefix(renderedHTML, "———") {
		return true
	}
	first := strings.TrimLeft(rawMarkdown, " \t\n\r")
	return strings.HasPrefix(first, "#") || startsWithOrderedListMarker(first)
}

func startsWithOrderedListMarker(s string) bool {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i > 0 && i+2 <= len(s) && (s[i:i+2] == ". " || s[i:i+2] == ") ")
}

func sanitizeCodeLang(info string) string {
	token := strings.TrimSpace(info)
	if idx := strings.IndexAny(token, " \t\r\n,"); idx >= 0 {
		token = token[:idx]
	}
	if token == "" || len(token) > 32 || strings.EqualFold(token, "metric") {
		return ""
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' && c != '+' && c != '#' && c != '.' {
			return ""
		}
	}
	return token
}

func resolveSafeHref(dest string) (string, bool) {
	trimmed := strings.TrimSpace(dest)
	if trimmed == "" {
		return "", false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tg://") {
		return trimmed, true
	}
	return "", false
}

func resolveAutoLinkHref(kind ast.AutoLinkType, dest string) (string, bool) {
	if kind == ast.AutoLinkEmail {
		trimmed := strings.TrimSpace(dest)
		if trimmed == "" {
			return "", false
		}
		return "mailto:" + trimmed, true
	}
	return resolveSafeHref(dest)
}

func isUnsafeScheme(dest string) bool {
	lower := strings.ToLower(strings.TrimSpace(dest))
	return strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "vbscript:")
}

type inlineStyleKind int

const (
	styleBold inlineStyleKind = iota + 1
	styleItalic
	styleStrike
	styleLink
)

type inlineStyle struct {
	kind inlineStyleKind
	href string
}

func (s inlineStyle) openTag(b *strings.Builder) {
	switch s.kind {
	case styleBold:
		b.WriteString("<b>")
	case styleItalic:
		b.WriteString("<i>")
	case styleStrike:
		b.WriteString("<s>")
	case styleLink:
		b.WriteString(`<a href="`)
		b.WriteString(escapeAttr(s.href))
		b.WriteString(`">`)
	}
}

func (s inlineStyle) closeTag(b *strings.Builder) {
	switch s.kind {
	case styleBold:
		b.WriteString("</b>")
	case styleItalic:
		b.WriteString("</i>")
	case styleStrike:
		b.WriteString("</s>")
	case styleLink:
		b.WriteString("</a>")
	}
}

type listState struct {
	ordered  bool
	nextNum  int
	spacious bool
}

type htmlRenderer struct {
	src                    []byte
	out                    strings.Builder
	styleStack             []inlineStyle
	emittedStyles          []inlineStyle
	listStack              []listState
	blockquoteDepth        int
	needsBlockSep          bool
	atItemStart            bool
	pendingTaskBulletStart int // -1 when none
}

func (r *htmlRenderer) finish() string {
	r.closeAllEmittedInline()
	if r.blockquoteDepth > 0 {
		r.closeBlockquoteTag()
	}
	return strings.Trim(r.out.String(), "\n")
}

func (r *htmlRenderer) renderChildren(parent ast.Node) {
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		r.renderNode(child)
	}
}

func (r *htmlRenderer) renderNode(n ast.Node) {
	if r.renderBlockNode(n) {
		return
	}
	if r.renderInlineNode(n) {
		return
	}
	r.renderChildren(n)
}

func (r *htmlRenderer) renderBlockNode(n ast.Node) bool {
	switch node := n.(type) {
	case *ast.Document:
		r.renderChildren(node)
	case *ast.Paragraph, *ast.TextBlock:
		r.renderParagraph(node)
	case *ast.Heading:
		r.emitBlockSepFor(node)
		r.styleStack = append(r.styleStack, inlineStyle{kind: styleBold})
		r.renderChildren(node)
		r.popInlineStyle(styleBold)
		r.endBlock()
	case *ast.Blockquote:
		r.renderBlockquote(node)
	case *ast.FencedCodeBlock:
		r.renderFencedCodeBlock(node)
	case *ast.CodeBlock:
		r.renderCodeBlock(node)
	case *ast.List:
		r.renderList(node)
	case *ast.ListItem:
		r.renderListItem(node)
	case *ast.ThematicBreak:
		r.prepareNestedBlockSep()
		r.emitBlockSepFor(node)
		r.closeAllEmittedInline()
		r.out.WriteString("———")
		r.atItemStart = false
		r.needsBlockSep = true
	case *extast.Table:
		r.renderTable(node)
	case *ast.HTMLBlock:
		r.emitBlockSepFor(node)
		if raw := strings.TrimRight(collectLines(node, r.src), "\n"); raw != "" {
			r.emitText(raw)
			r.endBlock()
		}
	default:
		return false
	}
	return true
}

func (r *htmlRenderer) renderInlineNode(n ast.Node) bool {
	switch node := n.(type) {
	case *ast.Emphasis:
		kind := styleItalic
		if node.Level >= 2 {
			kind = styleBold
		}
		r.styleStack = append(r.styleStack, inlineStyle{kind: kind})
		r.renderChildren(node)
		r.popInlineStyle(kind)
	case *extast.Strikethrough:
		r.styleStack = append(r.styleStack, inlineStyle{kind: styleStrike})
		r.renderChildren(node)
		r.popInlineStyle(styleStrike)
	case *ast.CodeSpan:
		r.emitInlineCode(collectInlinePlain(node, r.src))
	case *ast.Link:
		r.renderLink(node)
	case *ast.AutoLink:
		r.renderAutoLink(node)
	case *ast.Image:
		r.renderImage(node)
	case *extast.TaskCheckBox:
		r.renderTaskCheckBox(node)
	case *ast.RawHTML:
		r.renderRawHTML(node)
	case *ast.Text:
		if val := string(node.Value(r.src)); val != "" {
			r.emitText(val)
		}
		if node.HardLineBreak() || node.SoftLineBreak() {
			r.emitLineBreak()
		}
	case *ast.String:
		if len(node.Value) > 0 {
			r.emitText(string(node.Value))
		}
	default:
		return false
	}
	return true
}

func (r *htmlRenderer) renderBlockquote(node *ast.Blockquote) {
	r.prepareNestedBlockSep()
	r.blockquoteDepth++
	if r.blockquoteDepth == 1 {
		r.emitBlockSepFor(node)
		r.out.WriteString("<blockquote>")
		r.needsBlockSep = false
		r.atItemStart = false
	}
	r.renderChildren(node)
	r.closeAllEmittedInline()
	r.blockquoteDepth--
	if r.blockquoteDepth == 0 {
		r.closeBlockquoteTag()
		r.needsBlockSep = r.out.Len() > 0
	}
}

func (r *htmlRenderer) renderFencedCodeBlock(node *ast.FencedCodeBlock) {
	r.prepareNestedBlockSep()
	r.emitBlockSepFor(node)
	r.closeAllEmittedInline()
	lang := sanitizeCodeLang(string(node.Language(r.src)))
	body := strings.TrimSuffix(collectLines(node, r.src), "\n")
	if lang != "" {
		r.out.WriteString(`<pre><code class="language-`)
		r.out.WriteString(lang)
		r.out.WriteString(`">`)
		writeEscapedHTML(&r.out, body)
		r.out.WriteString("</code></pre>")
	} else {
		r.out.WriteString("<pre>")
		writeEscapedHTML(&r.out, body)
		r.out.WriteString("</pre>")
	}
	r.atItemStart = false
	r.needsBlockSep = true
}

func (r *htmlRenderer) renderCodeBlock(node *ast.CodeBlock) {
	r.prepareNestedBlockSep()
	r.emitBlockSepFor(node)
	r.closeAllEmittedInline()
	body := strings.TrimSuffix(collectLines(node, r.src), "\n")
	r.out.WriteString("<pre>")
	writeEscapedHTML(&r.out, body)
	r.out.WriteString("</pre>")
	r.atItemStart = false
	r.needsBlockSep = true
}

func (r *htmlRenderer) renderList(node *ast.List) {
	if len(r.listStack) > 0 && !r.atItemStart {
		r.needsBlockSep = true
	}
	st := listState{
		ordered:  node.IsOrdered(),
		nextNum:  node.Start,
		spacious: len(r.listStack) == 0 && listHasLongItem(node, r.src),
	}
	if st.ordered && st.nextNum == 0 {
		st.nextNum = 1
	}
	r.listStack = append(r.listStack, st)
	r.renderChildren(node)
	r.listStack = r.listStack[:len(r.listStack)-1]
	r.endBlock()
}

func (r *htmlRenderer) renderListItem(node *ast.ListItem) {
	r.emitListItemSep(node)
	depth := len(r.listStack) - 1
	for i := 0; i < depth; i++ {
		r.out.WriteString("  ")
	}
	r.pendingTaskBulletStart = -1
	if len(r.listStack) > 0 && r.listStack[len(r.listStack)-1].ordered {
		cur := r.listStack[len(r.listStack)-1].nextNum
		r.listStack[len(r.listStack)-1].nextNum++
		fmt.Fprintf(&r.out, "%d. ", cur)
	} else {
		r.pendingTaskBulletStart = r.out.Len()
		r.out.WriteString("• ")
	}
	r.needsBlockSep = false
	r.atItemStart = true
	r.renderChildren(node)
	r.pendingTaskBulletStart = -1
	r.atItemStart = false
	r.endBlock()
}

func (r *htmlRenderer) emitListItemSep(node *ast.ListItem) {
	if parent, ok := node.Parent().(*ast.List); ok && node.PreviousSibling() == nil {
		r.emitBlockSepFor(parent)
		return
	}
	if len(r.listStack) > 0 && r.listStack[len(r.listStack)-1].spacious {
		r.emitBlankSep()
		return
	}
	r.emitBlockSepFor(node)
}

func (r *htmlRenderer) emitBlankSep() {
	cur := r.out.String()
	if !r.needsBlockSep || cur == "" || strings.HasSuffix(cur, "<blockquote>") {
		r.needsBlockSep = false
		return
	}
	r.closeAllEmittedInline()
	r.out.WriteString("\n\n")
	r.needsBlockSep = false
}

func listHasLongItem(node *ast.List, src []byte) bool {
	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		if utf8.RuneCountInString(strings.TrimSpace(collectInlinePlain(child, src))) > spaciousListItemRunes {
			return true
		}
	}
	return false
}

func (r *htmlRenderer) renderTable(node *extast.Table) {
	r.prepareNestedBlockSep()
	r.emitBlockSepFor(node)
	r.closeAllEmittedInline()
	if rendered := renderTablePre(node, r.src); rendered != "" {
		r.out.WriteString(rendered)
		r.atItemStart = false
		r.needsBlockSep = true
	}
}

func (r *htmlRenderer) renderLink(node *ast.Link) {
	dest := string(node.Destination)
	if href, ok := resolveSafeHref(dest); ok {
		r.styleStack = append(r.styleStack, inlineStyle{kind: styleLink, href: href})
		r.renderChildren(node)
		r.popInlineStyle(styleLink)
		return
	}
	if trimmed := strings.TrimSpace(dest); trimmed != "" && !isUnsafeScheme(trimmed) {
		startLen := r.out.Len()
		r.renderChildren(node)
		writtenPlain := StripTelegramHTML(r.out.String()[startLen:])
		if writtenPlain != "" && writtenPlain != trimmed {
			r.emitText(" (" + trimmed + ")")
		}
		return
	}
	r.renderChildren(node)
}

func (r *htmlRenderer) renderAutoLink(node *ast.AutoLink) {
	url := string(node.URL(r.src))
	label := string(node.Label(r.src))
	if href, ok := resolveAutoLinkHref(node.AutoLinkType, url); ok {
		r.styleStack = append(r.styleStack, inlineStyle{kind: styleLink, href: href})
		r.emitText(label)
		r.popInlineStyle(styleLink)
		return
	}
	r.emitText(label)
}

func (r *htmlRenderer) renderImage(node *ast.Image) {
	alt := strings.TrimSpace(collectInlinePlain(node, r.src))
	href, ok := resolveSafeHref(string(node.Destination))
	if ok && !r.inLink() {
		label := alt
		if label == "" {
			label = href
		}
		r.styleStack = append(r.styleStack, inlineStyle{kind: styleLink, href: href})
		r.emitText(label)
		r.popInlineStyle(styleLink)
		return
	}
	if alt != "" {
		r.emitText(alt)
	}
}

func (r *htmlRenderer) renderTaskCheckBox(node *extast.TaskCheckBox) {
	marker := "☐ "
	if node.IsChecked {
		marker = "☑ "
	}
	if r.pendingTaskBulletStart >= 0 {
		cur := r.out.String()
		if r.pendingTaskBulletStart <= len(cur) && cur[r.pendingTaskBulletStart:] == "• " {
			prefix := cur[:r.pendingTaskBulletStart]
			r.out.Reset()
			r.out.WriteString(prefix)
			r.out.WriteString(marker)
		}
		r.pendingTaskBulletStart = -1
	}
}

func (r *htmlRenderer) renderRawHTML(node *ast.RawHTML) {
	var buf bytes.Buffer
	for i := 0; i < node.Segments.Len(); i++ {
		seg := node.Segments.At(i)
		buf.Write(seg.Value(r.src))
	}
	if raw := strings.TrimRight(buf.String(), "\n"); raw != "" {
		r.emitText(raw)
	}
}

func (r *htmlRenderer) renderParagraph(node ast.Node) {
	if r.atItemStart {
		r.atItemStart = false
	} else {
		r.emitBlockSepFor(node)
		r.pushListContinuationIndent()
	}
	r.renderChildren(node)
	r.endBlock()
}

func (r *htmlRenderer) closeBlockquoteTag() {
	cur := r.out.String()
	if strings.HasSuffix(cur, "<blockquote>") {
		r.out.Reset()
		r.out.WriteString(strings.TrimSuffix(cur, "<blockquote>"))
	} else {
		r.out.WriteString("</blockquote>")
	}
}

func (r *htmlRenderer) endBlock() {
	r.closeAllEmittedInline()
	r.needsBlockSep = r.out.Len() > 0
}

func (r *htmlRenderer) prepareNestedBlockSep() {
	cur := r.out.String()
	if !r.needsBlockSep && !r.atItemStart && cur != "" &&
		!strings.HasSuffix(cur, "\n") && !strings.HasSuffix(cur, "<blockquote>") {
		r.needsBlockSep = true
	}
}

func (r *htmlRenderer) emitBlockSepFor(node ast.Node) {
	cur := r.out.String()
	if !r.needsBlockSep || cur == "" || strings.HasSuffix(cur, "<blockquote>") {
		r.needsBlockSep = false
		return
	}
	r.closeAllEmittedInline()
	if node.HasBlankPreviousLines() {
		r.out.WriteString("\n\n")
	} else {
		r.out.WriteByte('\n')
	}
	r.needsBlockSep = false
}

func (r *htmlRenderer) pushListContinuationIndent() {
	if len(r.listStack) > 0 && strings.HasSuffix(r.out.String(), "\n") {
		for range r.listStack {
			r.out.WriteString("  ")
		}
	}
}

func (r *htmlRenderer) inLink() bool {
	for _, s := range r.styleStack {
		if s.kind == styleLink {
			return true
		}
	}
	return false
}

func (r *htmlRenderer) emitText(t string) {
	if t == "" {
		return
	}
	r.atItemStart = false
	r.pendingTaskBulletStart = -1
	r.syncInlineOpen()
	writeEscapedHTML(&r.out, t)
}

func (r *htmlRenderer) emitInlineCode(code string) {
	r.atItemStart = false
	r.pendingTaskBulletStart = -1
	if r.inLink() {
		r.syncInlineOpen()
		writeEscapedHTML(&r.out, code)
		return
	}
	// Telegram forbids nesting <code> inside <b>/<i>/<s>; close them temporarily.
	r.closeAllEmittedInline()
	r.out.WriteString("<code>")
	writeEscapedHTML(&r.out, code)
	r.out.WriteString("</code>")
}

func (r *htmlRenderer) emitLineBreak() {
	r.atItemStart = false
	r.pendingTaskBulletStart = -1
	r.out.WriteByte('\n')
}

func (r *htmlRenderer) desiredInlineStyles() []inlineStyle {
	desired := make([]inlineStyle, 0, len(r.styleStack))
	for _, s := range r.styleStack {
		dup := false
		for _, ex := range desired {
			if ex.kind == s.kind {
				dup = true
				break
			}
		}
		if !dup {
			desired = append(desired, s)
		}
	}
	return desired
}

func (r *htmlRenderer) syncInlineOpen() {
	desired := r.desiredInlineStyles()
	common := 0
	for common < len(r.emittedStyles) && common < len(desired) && r.emittedStyles[common] == desired[common] {
		common++
	}
	for i := len(r.emittedStyles) - 1; i >= common; i-- {
		r.emittedStyles[i].closeTag(&r.out)
	}
	r.emittedStyles = r.emittedStyles[:common]
	for _, s := range desired[common:] {
		s.openTag(&r.out)
		r.emittedStyles = append(r.emittedStyles, s)
	}
}

func (r *htmlRenderer) popInlineStyle(kind inlineStyleKind) {
	for i := len(r.styleStack) - 1; i >= 0; i-- {
		if r.styleStack[i].kind == kind {
			r.styleStack = append(r.styleStack[:i], r.styleStack[i+1:]...)
			break
		}
	}
	desired := r.desiredInlineStyles()
	common := 0
	for common < len(r.emittedStyles) && common < len(desired) && r.emittedStyles[common] == desired[common] {
		common++
	}
	for i := len(r.emittedStyles) - 1; i >= common; i-- {
		r.emittedStyles[i].closeTag(&r.out)
	}
	r.emittedStyles = r.emittedStyles[:common]
}

func (r *htmlRenderer) closeAllEmittedInline() {
	for i := len(r.emittedStyles) - 1; i >= 0; i-- {
		r.emittedStyles[i].closeTag(&r.out)
	}
	r.emittedStyles = r.emittedStyles[:0]
}

func collectLines(n ast.Node, src []byte) string {
	var b strings.Builder
	lines := n.Lines()
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		b.Write(seg.Value(src))
	}
	return b.String()
}

func collectInlinePlain(parent ast.Node, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(parent, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.Text:
			b.Write(node.Value(src))
			if node.SoftLineBreak() || node.HardLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.String:
			b.Write(node.Value)
		case *ast.RawHTML:
			for i := 0; i < node.Segments.Len(); i++ {
				seg := node.Segments.At(i)
				b.Write(seg.Value(src))
			}
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}

func renderTablePre(tbl *extast.Table, src []byte) string {
	var rows [][]string
	hasHeader := false
	for child := tbl.FirstChild(); child != nil; child = child.NextSibling() {
		switch rowNode := child.(type) {
		case *extast.TableHeader:
			hasHeader = true
			rows = append(rows, collectTableRow(rowNode, src))
		case *extast.TableRow:
			rows = append(rows, collectTableRow(rowNode, src))
		}
	}
	if len(rows) == 0 {
		return ""
	}
	colCount := 0
	for _, row := range rows {
		if len(row) > colCount {
			colCount = len(row)
		}
	}
	if colCount == 0 {
		return ""
	}
	widths := make([]int, colCount)
	for _, row := range rows {
		for i, cell := range row {
			if n := utf8.RuneCountInString(cell); n > widths[i] {
				widths[i] = n
			}
		}
	}
	lines := make([]string, 0, len(rows)+1)
	for rowIdx, row := range rows {
		lines = append(lines, formatTableRow(row, widths))
		if hasHeader && rowIdx == 0 {
			seps := make([]string, colCount)
			for i, w := range widths {
				if w < 1 {
					w = 1
				}
				seps[i] = strings.Repeat("-", w)
			}
			lines = append(lines, strings.Join(seps, "-+-"))
		}
	}
	return "<pre>" + escapeHTML(strings.Join(lines, "\n")) + "</pre>"
}

func collectTableRow(rowNode ast.Node, src []byte) []string {
	var cells []string
	for cell := rowNode.FirstChild(); cell != nil; cell = cell.NextSibling() {
		cells = append(cells, strings.TrimSpace(collectInlinePlain(cell, src)))
	}
	return cells
}

func formatTableRow(row []string, widths []int) string {
	var b strings.Builder
	for i, w := range widths {
		if i > 0 {
			b.WriteString(" | ")
		}
		cell := ""
		if i < len(row) {
			cell = row[i]
		}
		b.WriteString(cell)
		if i+1 < len(widths) {
			if pad := w - utf8.RuneCountInString(cell); pad > 0 {
				b.WriteString(strings.Repeat(" ", pad))
			}
		}
	}
	return strings.TrimRight(b.String(), " ")
}

type htmlTokenKind int

const (
	tokOpenTag htmlTokenKind = iota + 1
	tokCloseTag
	tokEntity
	tokRune
)

type htmlToken struct {
	kind  htmlTokenKind
	raw   string
	close string
	r     rune
}

func (t htmlToken) utf16Len() int {
	switch t.kind {
	case tokOpenTag, tokCloseTag:
		return 0
	case tokEntity:
		return 1
	case tokRune:
		n := utf16.RuneLen(t.r)
		if n < 0 {
			return 1
		}
		return n
	default:
		return 0
	}
}

func tokenizeTelegramHTML(html string) []htmlToken {
	tokens := make([]htmlToken, 0, len(html))
	for i := 0; i < len(html); {
		if html[i] == '<' {
			if end := strings.IndexByte(html[i:], '>'); end >= 0 {
				raw := html[i : i+end+1]
				if strings.HasPrefix(raw, "</") {
					tokens = append(tokens, htmlToken{kind: tokCloseTag})
				} else {
					tokens = append(tokens, htmlToken{
						kind:  tokOpenTag,
						raw:   raw,
						close: closingTagFor(raw),
					})
				}
				i += end + 1
				continue
			}
		}
		if html[i] == '&' {
			if entLen := scanHTMLEntity(html[i:]); entLen > 0 {
				tokens = append(tokens, htmlToken{kind: tokEntity, raw: html[i : i+entLen]})
				i += entLen
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(html[i:])
		tokens = append(tokens, htmlToken{kind: tokRune, r: r})
		i += size
	}
	return tokens
}

func scanHTMLEntity(rest string) int {
	limit := len(rest)
	if limit > 10 {
		limit = 10
	}
	semi := strings.IndexByte(rest[1:limit], ';')
	if semi <= 0 {
		return 0
	}
	name := rest[1 : 1+semi]
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '#' {
			return 0
		}
	}
	return semi + 2
}

func closingTagFor(openTag string) string {
	inner := strings.TrimSuffix(strings.TrimPrefix(openTag, "<"), ">")
	fields := strings.Fields(inner)
	if len(fields) == 0 {
		return ""
	}
	switch fields[0] {
	case "b", "strong":
		return "</b>"
	case "i", "em":
		return "</i>"
	case "s", "strike", "del":
		return "</s>"
	case "u":
		return "</u>"
	case "code":
		return "</code>"
	case "pre":
		return "</pre>"
	case "blockquote":
		return "</blockquote>"
	case "a":
		return "</a>"
	default:
		return ""
	}
}

func totalVisibleUTF16(tokens []htmlToken) int {
	total := 0
	for _, t := range tokens {
		total += t.utf16Len()
	}
	return total
}

type splitPoint struct {
	emitEnd   int
	nextStart int
}

func chooseSplitPoint(tokens []htmlToken, start, budget int) splitPoint {
	minPreferred := budget / 3
	visible := 0
	scanEnd := start
	var bestPara, bestLine, bestSpace *splitPoint
	prevNewlineIdx := -1

	for scanEnd < len(tokens) {
		n := tokens[scanEnd].utf16Len()
		if visible+n > budget {
			break
		}
		tokIdx := scanEnd
		visible += n
		isNL := tokens[tokIdx].kind == tokRune && tokens[tokIdx].r == '\n'
		isSpace := tokens[tokIdx].kind == tokRune && (tokens[tokIdx].r == ' ' || tokens[tokIdx].r == '\t')
		scanEnd++

		if visible >= minPreferred {
			if isNL && prevNewlineIdx >= 0 {
				sp := splitPoint{emitEnd: prevNewlineIdx, nextStart: scanEnd}
				bestPara = &sp
			} else if isNL {
				sp := splitPoint{emitEnd: tokIdx, nextStart: scanEnd}
				bestLine = &sp
			} else if isSpace {
				sp := splitPoint{emitEnd: tokIdx, nextStart: scanEnd}
				bestSpace = &sp
			}
		}
		if isNL {
			prevNewlineIdx = tokIdx
		} else {
			prevNewlineIdx = -1
		}
	}

	if scanEnd == start && start < len(tokens) {
		return splitPoint{emitEnd: start + 1, nextStart: start + 1}
	}
	if bestPara != nil {
		return *bestPara
	}
	if bestLine != nil {
		return *bestLine
	}
	if bestSpace != nil {
		return *bestSpace
	}
	return splitPoint{emitEnd: scanEnd, nextStart: scanEnd}
}

type tagPair struct {
	open  string
	close string
}

func emitChunkSlice(slice []htmlToken, openStack *[]tagPair) string {
	desired := append([]tagPair(nil), (*openStack)...)
	var emitted []tagPair
	var out strings.Builder

	syncTags := func() {
		for len(emitted) < len(desired) {
			tag := desired[len(emitted)]
			out.WriteString(tag.open)
			emitted = append(emitted, tag)
		}
	}

	for _, tok := range slice {
		switch tok.kind {
		case tokOpenTag:
			if tok.close != "" {
				desired = append(desired, tagPair{open: tok.raw, close: tok.close})
			}
		case tokCloseTag:
			if len(desired) > 0 {
				desired = desired[:len(desired)-1]
			}
			for len(emitted) > len(desired) {
				tag := emitted[len(emitted)-1]
				emitted = emitted[:len(emitted)-1]
				out.WriteString(tag.close)
			}
		case tokEntity:
			syncTags()
			out.WriteString(tok.raw)
		case tokRune:
			syncTags()
			out.WriteRune(tok.r)
		}
	}
	for i := len(emitted) - 1; i >= 0; i-- {
		out.WriteString(emitted[i].close)
	}
	*openStack = desired
	return out.String()
}
