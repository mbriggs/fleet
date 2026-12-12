//! Deterministic Markdown-to-Telegram-HTML formatter and HTML-aware chunker.
//!
//! Agents and daemon messages stay in standard Markdown (which the web dashboard renders
//! natively). At the Telegram transport boundary, Markdown is translated into Telegram's
//! supported HTML subset (`<b>`, `<i>`, `<s>`, `<code>`, `<pre>`, `<a>`, `<blockquote>`),
//! respecting Telegram's entity nesting rules and 4,096 UTF-16 code-unit limit.

use std::fmt::Write as _;

use fleet_core::ids::AgentId;
use pulldown_cmark::{CodeBlockKind, Event, LinkType, Options, Parser, Tag, TagEnd};

const TRUNCATION_SUFFIX: &str = "\n…[truncated]";
const TRUNCATION_SUFFIX_UTF16: usize = 13;

/// Convert standard CommonMark/GFM Markdown into valid Telegram Bot API HTML.
#[must_use]
pub fn markdown_to_telegram_html(markdown: &str) -> String {
    let normalized = normalize_line_endings(markdown);
    let mut opts = Options::empty();
    opts.insert(Options::ENABLE_STRIKETHROUGH);
    opts.insert(Options::ENABLE_TABLES);
    opts.insert(Options::ENABLE_TASKLISTS);

    let mut renderer = TelegramHtmlRenderer::new(&normalized);
    for (event, range) in Parser::new_ext(&normalized, opts).into_offset_iter() {
        renderer.handle_event(event, range.start, range.end);
    }
    let rendered = renderer.finish();
    if rendered.is_empty() && !normalized.trim().is_empty() {
        return escape_html(normalized.trim());
    }
    rendered
}

/// Render an agent-prefixed notification as Telegram HTML without letting the prefix
/// interfere with block-level Markdown at the start of `body`.
#[must_use]
pub fn format_notification_html(agent_id: Option<&AgentId>, body: &str) -> String {
    let body_html = markdown_to_telegram_html(body);
    let Some(agent) = agent_id else {
        return body_html;
    };
    let prefix = format!("<b>[{}]</b>", escape_html(agent.as_str()));
    if body_html.is_empty() {
        return prefix;
    }
    if starts_with_block_element(body, &body_html) {
        format!("{prefix}\n{body_html}")
    } else {
        format!("{prefix} {body_html}")
    }
}

/// Render a `fleet ask` question header and Markdown body as Telegram HTML.
#[must_use]
pub fn format_question_html(agent_id: Option<&AgentId>, short_id: &str, body: &str) -> String {
    let header = match agent_id {
        Some(a) => format!("[{a}] Question ({short_id}):"),
        None => format!("Question ({short_id}):"),
    };
    let header_html = format!("<b>{}</b>", escape_html(&header));
    let body_html = markdown_to_telegram_html(body);
    if body_html.is_empty() {
        header_html
    } else {
        format!("{header_html}\n{body_html}")
    }
}

/// Strip Telegram HTML tags and unescape entities to produce readable plain text
/// for the rare HTTP 400 entity-parse fallback path.
#[must_use]
pub fn strip_telegram_html(html: &str) -> String {
    let mut plain = String::with_capacity(html.len());
    let mut chars = html.chars().peekable();
    while let Some(ch) = chars.next() {
        if ch == '<' {
            for inner in chars.by_ref() {
                if inner == '>' {
                    break;
                }
            }
            continue;
        }
        if ch == '&' {
            let mut entity = String::new();
            let mut closed = false;
            for inner in chars.by_ref() {
                if inner == ';' {
                    closed = true;
                    break;
                }
                entity.push(inner);
                if entity.len() >= 8 {
                    break;
                }
            }
            if closed {
                decode_html_entity(&entity, &mut plain);
            } else {
                plain.push('&');
                plain.push_str(&entity);
            }
            continue;
        }
        plain.push(ch);
    }
    plain
}

fn decode_html_entity(entity: &str, out: &mut String) {
    match entity {
        "amp" => out.push('&'),
        "lt" => out.push('<'),
        "gt" => out.push('>'),
        "quot" => out.push('"'),
        _ => {
            out.push('&');
            out.push_str(entity);
            out.push(';');
        }
    }
}

/// Split Telegram HTML into at most `max_chunks` chunks, each at most `max_utf16_units`
/// visible UTF-16 code units, preserving valid balanced tags across every split boundary.
#[must_use]
pub fn split_telegram_html(html: &str, max_utf16_units: usize, max_chunks: usize) -> Vec<String> {
    if max_chunks == 0 || max_utf16_units == 0 {
        return Vec::new();
    }
    let tokens = tokenize_telegram_html(html);
    if total_visible_utf16(&tokens) <= max_utf16_units {
        return vec![html.to_owned()];
    }

    let mut chunks = Vec::new();
    let mut open_stack: Vec<(&str, &'static str)> = Vec::new();
    let mut idx = 0usize;

    for chunk_idx in 0..max_chunks {
        let remaining = total_visible_utf16(&tokens[idx..]);
        if remaining == 0 {
            break;
        }
        let is_last = chunk_idx + 1 == max_chunks;
        let truncated = is_last && remaining > max_utf16_units;
        let budget = if truncated {
            max_utf16_units.saturating_sub(TRUNCATION_SUFFIX_UTF16)
        } else {
            max_utf16_units
        };

        let split = if !truncated && remaining <= max_utf16_units {
            SplitPoint {
                emit_end: tokens.len(),
                next_start: tokens.len(),
            }
        } else {
            choose_split_point(&tokens, idx, budget)
        };

        let mut chunk = emit_chunk_slice(&tokens[idx..split.emit_end], &mut open_stack);
        if truncated {
            chunk.push_str(TRUNCATION_SUFFIX);
        }
        chunks.push(chunk);

        if truncated || split.next_start >= tokens.len() {
            break;
        }
        idx = split.next_start;
    }

    chunks
}

fn normalize_line_endings(input: &str) -> String {
    if !input.contains('\r') {
        return input.to_owned();
    }
    input.replace("\r\n", "\n").replace('\r', "\n")
}

fn escape_html(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    push_escaped_html(&mut out, text);
    out
}

fn push_escaped_html(out: &mut String, text: &str) {
    for ch in text.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            _ => out.push(ch),
        }
    }
}

fn escape_attr(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for ch in value.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            _ => out.push(ch),
        }
    }
    out
}

fn starts_with_block_element(raw_markdown: &str, rendered_html: &str) -> bool {
    if rendered_html.starts_with("<pre")
        || rendered_html.starts_with("<blockquote")
        || rendered_html.starts_with("• ")
        || rendered_html.starts_with("☑ ")
        || rendered_html.starts_with("☐ ")
        || rendered_html.starts_with("———")
    {
        return true;
    }
    let first = raw_markdown.trim_start();
    first.starts_with('#') || starts_with_ordered_list_marker(first)
}

fn starts_with_ordered_list_marker(text: &str) -> bool {
    let digits = text.bytes().take_while(u8::is_ascii_digit).count();
    digits > 0
        && text
            .as_bytes()
            .get(digits..digits + 2)
            .is_some_and(|pair| pair == b". " || pair == b") ")
}

fn has_blank_line_between(src: &str, prev_end: usize, curr_start: usize) -> bool {
    let prefix = src.get(..prev_end).unwrap_or("");
    let trimmed_prev = prefix.trim_end_matches([' ', '\t', '\n']).len();
    let start = trimmed_prev.min(curr_start);
    let gap = src.get(start..curr_start).unwrap_or("");
    gap.bytes().filter(|&b| b == b'\n').count() >= 2
}

fn sanitize_code_lang(info: &str) -> Option<String> {
    let token = info
        .split(|c: char| c.is_whitespace() || c == ',')
        .next()
        .unwrap_or("")
        .trim();
    if token.is_empty() || token.len() > 32 || token.eq_ignore_ascii_case("metric") {
        return None;
    }
    if token
        .chars()
        .all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '-' | '+' | '#' | '.'))
    {
        Some(token.to_owned())
    } else {
        None
    }
}

fn resolve_safe_href(link_type: LinkType, dest: &str) -> Option<String> {
    let trimmed = dest.trim();
    if trimmed.is_empty() {
        return None;
    }
    if link_type == LinkType::Email {
        return Some(format!("mailto:{trimmed}"));
    }
    let lower = trimmed.to_ascii_lowercase();
    if lower.starts_with("https://")
        || lower.starts_with("http://")
        || lower.starts_with("mailto:")
        || lower.starts_with("tg://")
    {
        Some(trimmed.to_owned())
    } else {
        None
    }
}

fn is_unsafe_scheme(dest: &str) -> bool {
    let lower = dest.trim().to_ascii_lowercase();
    lower.starts_with("javascript:") || lower.starts_with("data:") || lower.starts_with("vbscript:")
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum InlineStyle {
    Bold,
    Italic,
    Strike,
    Link(String),
}

impl InlineStyle {
    fn open_tag(&self, out: &mut String) {
        match self {
            Self::Bold => out.push_str("<b>"),
            Self::Italic => out.push_str("<i>"),
            Self::Strike => out.push_str("<s>"),
            Self::Link(href) => {
                let _ = write!(out, "<a href=\"{}\">", escape_attr(href));
            }
        }
    }

    fn close_tag(&self, out: &mut String) {
        match self {
            Self::Bold => out.push_str("</b>"),
            Self::Italic => out.push_str("</i>"),
            Self::Strike => out.push_str("</s>"),
            Self::Link(_) => out.push_str("</a>"),
        }
    }

    fn is_same_kind(&self, other: &Self) -> bool {
        matches!(
            (self, other),
            (Self::Bold, Self::Bold)
                | (Self::Italic, Self::Italic)
                | (Self::Strike, Self::Strike)
                | (Self::Link(_), Self::Link(_))
        )
    }
}

#[derive(Debug, Clone, Copy)]
enum ListKind {
    Unordered,
    Ordered(u64),
}

#[derive(Debug)]
struct CodeBlockBuf {
    lang: Option<String>,
    text: String,
}

#[derive(Debug, Default)]
struct TableBuf {
    rows: Vec<Vec<String>>,
    current_row: Vec<String>,
    current_cell: String,
    has_header: bool,
}

impl TableBuf {
    fn format_pre(&self) -> String {
        if self.rows.is_empty() {
            return String::new();
        }
        let col_count = self.rows.iter().map(Vec::len).max().unwrap_or(0);
        if col_count == 0 {
            return String::new();
        }
        let mut widths = vec![0usize; col_count];
        for row in &self.rows {
            for (idx, cell) in row.iter().enumerate() {
                if let Some(w) = widths.get_mut(idx) {
                    *w = (*w).max(cell.chars().count());
                }
            }
        }
        let mut lines = Vec::with_capacity(self.rows.len() + usize::from(self.has_header));
        for (row_idx, row) in self.rows.iter().enumerate() {
            lines.push(format_table_row(row, &widths));
            if self.has_header && row_idx == 0 {
                let sep = widths
                    .iter()
                    .map(|&w| "-".repeat(w.max(1)))
                    .collect::<Vec<_>>()
                    .join("-+-");
                lines.push(sep);
            }
        }
        format!("<pre>{}</pre>", escape_html(&lines.join("\n")))
    }
}

fn format_table_row(row: &[String], widths: &[usize]) -> String {
    let mut line = String::new();
    for (idx, &width) in widths.iter().enumerate() {
        if idx > 0 {
            line.push_str(" | ");
        }
        let cell = row.get(idx).map_or("", String::as_str);
        line.push_str(cell);
        if idx + 1 < widths.len() {
            let pad = width.saturating_sub(cell.chars().count());
            for _ in 0..pad {
                line.push(' ');
            }
        }
    }
    line.trim_end().to_owned()
}

#[derive(Debug)]
struct LinkFallback {
    dest: String,
    start_out_len: usize,
}

#[derive(Debug)]
struct ImageBuf {
    href: Option<String>,
    alt: String,
}

struct TelegramHtmlRenderer<'a> {
    src: &'a str,
    out: String,
    style_stack: Vec<InlineStyle>,
    emitted_styles: Vec<InlineStyle>,
    list_stack: Vec<ListKind>,
    blockquote_depth: usize,
    code_block: Option<CodeBlockBuf>,
    table: Option<TableBuf>,
    link_fallback: Option<LinkFallback>,
    image: Option<ImageBuf>,
    needs_block_sep: bool,
    last_block_end: usize,
    at_item_start: bool,
    pending_task_bullet_start: Option<usize>,
}

impl<'a> TelegramHtmlRenderer<'a> {
    fn new(src: &'a str) -> Self {
        Self {
            src,
            out: String::with_capacity(src.len() + 64),
            style_stack: Vec::new(),
            emitted_styles: Vec::new(),
            list_stack: Vec::new(),
            blockquote_depth: 0,
            code_block: None,
            table: None,
            link_fallback: None,
            image: None,
            needs_block_sep: false,
            last_block_end: 0,
            at_item_start: false,
            pending_task_bullet_start: None,
        }
    }

    fn finish(mut self) -> String {
        self.close_all_emitted_inline();
        if self.blockquote_depth > 0 {
            self.close_blockquote_tag();
        }
        self.out.trim_matches('\n').to_owned()
    }

    fn handle_event(&mut self, event: Event<'a>, start: usize, end: usize) {
        if self.handle_buffered_event(&event) {
            self.last_block_end = end;
            return;
        }
        match event {
            Event::Start(tag) => self.start_tag(tag, start),
            Event::End(tag_end) => self.end_tag(tag_end, end),
            Event::Text(text) => {
                self.emit_text(&text);
                self.last_block_end = end;
            }
            Event::Code(code) => {
                self.emit_inline_code(&code);
                self.last_block_end = end;
            }
            Event::Html(raw) | Event::InlineHtml(raw) => {
                self.emit_raw_html(&raw);
                self.last_block_end = end;
            }
            Event::SoftBreak | Event::HardBreak => {
                self.emit_line_break();
                self.last_block_end = end;
            }
            Event::Rule => {
                self.emit_rule(start, end);
            }
            Event::TaskListMarker(checked) => {
                self.apply_task_marker(if checked { "☑ " } else { "☐ " });
            }
            Event::FootnoteReference(label) => {
                self.emit_text(&format!("[{label}]"));
                self.last_block_end = end;
            }
            Event::InlineMath(math) | Event::DisplayMath(math) => {
                self.emit_inline_code(&math);
                self.last_block_end = end;
            }
        }
    }

    fn handle_buffered_event(&mut self, event: &Event<'a>) -> bool {
        if let Some(code_block) = self.code_block.as_mut() {
            return match event {
                Event::Text(t) | Event::Code(t) | Event::Html(t) | Event::InlineHtml(t) => {
                    code_block.text.push_str(t);
                    true
                }
                Event::SoftBreak | Event::HardBreak => {
                    code_block.text.push('\n');
                    true
                }
                Event::End(TagEnd::CodeBlock) => false,
                _ => true,
            };
        }
        if let Some(image) = self.image.as_mut() {
            return match event {
                Event::Text(t) | Event::Code(t) => {
                    image.alt.push_str(t);
                    true
                }
                Event::SoftBreak | Event::HardBreak => {
                    image.alt.push(' ');
                    true
                }
                Event::End(TagEnd::Image) => false,
                _ => true,
            };
        }
        if self.table.is_some() {
            return self.handle_table_event(event);
        }
        false
    }

    fn handle_table_event(&mut self, event: &Event<'a>) -> bool {
        let Some(table) = self.table.as_mut() else {
            return false;
        };
        match event {
            Event::End(TagEnd::Table) => false,
            Event::Start(Tag::TableHead) => {
                table.has_header = true;
                table.current_row.clear();
                true
            }
            Event::End(TagEnd::TableHead) => {
                if !table.current_row.is_empty() {
                    let row = std::mem::take(&mut table.current_row);
                    table.rows.push(row);
                }
                true
            }
            Event::Start(Tag::TableRow) => {
                table.current_row.clear();
                true
            }
            Event::End(TagEnd::TableRow) => {
                let row = std::mem::take(&mut table.current_row);
                table.rows.push(row);
                true
            }
            Event::Start(Tag::TableCell) => {
                table.current_cell.clear();
                true
            }
            Event::End(TagEnd::TableCell) => {
                let cell = std::mem::take(&mut table.current_cell).trim().to_owned();
                table.current_row.push(cell);
                true
            }
            Event::Text(t) | Event::Code(t) | Event::InlineHtml(t) | Event::Html(t) => {
                table.current_cell.push_str(t);
                true
            }
            Event::SoftBreak | Event::HardBreak => {
                table.current_cell.push(' ');
                true
            }
            _ => true,
        }
    }

    fn start_tag(&mut self, tag: Tag<'a>, start: usize) {
        match tag {
            Tag::Paragraph => self.start_paragraph(start),
            Tag::Heading { .. } => {
                self.emit_block_sep(start);
                self.style_stack.push(InlineStyle::Bold);
            }
            Tag::BlockQuote(_) => self.start_blockquote(start),
            Tag::CodeBlock(kind) => self.start_code_block(kind, start),
            Tag::List(first_num) => self.start_list(first_num),
            Tag::Item => self.start_item(start),
            Tag::Table(_) => {
                self.prepare_nested_block_sep();
                self.emit_block_sep(start);
                self.table = Some(TableBuf::default());
            }
            Tag::Strong => self.style_stack.push(InlineStyle::Bold),
            Tag::Emphasis => self.style_stack.push(InlineStyle::Italic),
            Tag::Strikethrough => self.style_stack.push(InlineStyle::Strike),
            Tag::Link {
                link_type,
                dest_url,
                ..
            } => self.start_link(link_type, &dest_url),
            Tag::Image { dest_url, .. } => {
                self.image = Some(ImageBuf {
                    href: resolve_safe_href(LinkType::Inline, &dest_url),
                    alt: String::new(),
                });
            }
            _ => {}
        }
    }

    fn end_tag(&mut self, tag_end: TagEnd, end: usize) {
        match tag_end {
            TagEnd::Paragraph => self.end_block(end),
            TagEnd::Heading(_) => {
                self.pop_inline_style(&InlineStyle::Bold);
                self.end_block(end);
            }
            TagEnd::BlockQuote(_) => self.end_blockquote(end),
            TagEnd::CodeBlock => self.end_code_block(end),
            TagEnd::List(_) => {
                self.list_stack.pop();
                self.end_block(end);
            }
            TagEnd::Item => {
                self.pending_task_bullet_start = None;
                self.at_item_start = false;
                self.end_block(end);
            }
            TagEnd::Table => self.end_table(end),
            TagEnd::Strong => self.pop_inline_style(&InlineStyle::Bold),
            TagEnd::Emphasis => self.pop_inline_style(&InlineStyle::Italic),
            TagEnd::Strikethrough => self.pop_inline_style(&InlineStyle::Strike),
            TagEnd::Link => self.end_link(),
            TagEnd::Image => self.end_image(),
            _ => {}
        }
    }

    fn start_paragraph(&mut self, start: usize) {
        if self.at_item_start {
            self.at_item_start = false;
            return;
        }
        self.emit_block_sep(start);
        self.push_list_continuation_indent();
    }

    fn start_blockquote(&mut self, start: usize) {
        self.prepare_nested_block_sep();
        self.blockquote_depth += 1;
        if self.blockquote_depth == 1 {
            self.emit_block_sep(start);
            self.out.push_str("<blockquote>");
            self.needs_block_sep = false;
            self.at_item_start = false;
        }
    }

    fn end_blockquote(&mut self, end: usize) {
        self.close_all_emitted_inline();
        self.blockquote_depth = self.blockquote_depth.saturating_sub(1);
        if self.blockquote_depth == 0 {
            self.close_blockquote_tag();
            self.needs_block_sep = !self.out.is_empty();
            self.last_block_end = end;
        }
    }

    fn close_blockquote_tag(&mut self) {
        if let Some(stripped) = self.out.strip_suffix("<blockquote>") {
            let new_len = stripped.len();
            self.out.truncate(new_len);
        } else {
            self.out.push_str("</blockquote>");
        }
    }

    fn start_code_block(&mut self, kind: CodeBlockKind<'a>, start: usize) {
        self.prepare_nested_block_sep();
        self.emit_block_sep(start);
        self.close_all_emitted_inline();
        let lang = match kind {
            CodeBlockKind::Fenced(info) => sanitize_code_lang(&info),
            CodeBlockKind::Indented => None,
        };
        self.code_block = Some(CodeBlockBuf {
            lang,
            text: String::new(),
        });
    }

    fn end_code_block(&mut self, end: usize) {
        let Some(block) = self.code_block.take() else {
            return;
        };
        let body = block.text.strip_suffix('\n').unwrap_or(&block.text);
        if let Some(lang) = block.lang {
            let _ = write!(
                self.out,
                "<pre><code class=\"language-{lang}\">{}</code></pre>",
                escape_html(body)
            );
        } else {
            let _ = write!(self.out, "<pre>{}</pre>", escape_html(body));
        }
        self.at_item_start = false;
        self.needs_block_sep = true;
        self.last_block_end = end;
    }

    fn start_list(&mut self, first_num: Option<u64>) {
        if !self.list_stack.is_empty() && !self.at_item_start {
            self.needs_block_sep = true;
        }
        let kind = match first_num {
            Some(n) => ListKind::Ordered(n),
            None => ListKind::Unordered,
        };
        self.list_stack.push(kind);
    }

    fn start_item(&mut self, start: usize) {
        self.emit_block_sep(start);
        let depth = self.list_stack.len().saturating_sub(1);
        for _ in 0..depth {
            self.out.push_str("  ");
        }
        match self.list_stack.last_mut() {
            Some(ListKind::Unordered) | None => {
                self.pending_task_bullet_start = Some(self.out.len());
                self.out.push_str("• ");
            }
            Some(ListKind::Ordered(n)) => {
                let current = *n;
                *n = n.saturating_add(1);
                self.pending_task_bullet_start = None;
                let _ = write!(self.out, "{current}. ");
            }
        }
        self.needs_block_sep = false;
        self.at_item_start = true;
    }

    fn apply_task_marker(&mut self, marker: &str) {
        if let Some(pos) = self.pending_task_bullet_start.take()
            && self.out.get(pos..) == Some("• ")
        {
            self.out.truncate(pos);
            self.out.push_str(marker);
        }
    }

    fn end_table(&mut self, end: usize) {
        let Some(table) = self.table.take() else {
            return;
        };
        let rendered = table.format_pre();
        if !rendered.is_empty() {
            self.close_all_emitted_inline();
            self.out.push_str(&rendered);
            self.at_item_start = false;
            self.needs_block_sep = true;
            self.last_block_end = end;
        }
    }

    fn start_link(&mut self, link_type: LinkType, dest_url: &str) {
        if let Some(href) = resolve_safe_href(link_type, dest_url) {
            self.style_stack.push(InlineStyle::Link(href));
        } else if !dest_url.trim().is_empty() && !is_unsafe_scheme(dest_url) {
            self.link_fallback = Some(LinkFallback {
                dest: dest_url.trim().to_owned(),
                start_out_len: self.out.len(),
            });
        }
    }

    fn end_link(&mut self) {
        if let Some(fb) = self.link_fallback.take() {
            let written = self.out.get(fb.start_out_len..).unwrap_or("");
            let written_plain = strip_telegram_html(written);
            if !written_plain.is_empty() && written_plain != fb.dest {
                self.emit_text(&format!(" ({})", fb.dest));
            }
            return;
        }
        self.pop_inline_style(&InlineStyle::Link(String::new()));
    }

    fn end_image(&mut self) {
        let Some(img) = self.image.take() else {
            return;
        };
        let alt = img.alt.trim();
        let in_link = self
            .style_stack
            .iter()
            .any(|s| matches!(s, InlineStyle::Link(_)));
        match (img.href, in_link) {
            (Some(href), false) => {
                let label = if alt.is_empty() {
                    href.clone()
                } else {
                    alt.to_owned()
                };
                self.style_stack.push(InlineStyle::Link(href));
                self.emit_text(&label);
                self.pop_inline_style(&InlineStyle::Link(String::new()));
            }
            _ if !alt.is_empty() => self.emit_text(alt),
            _ => {}
        }
    }

    fn emit_rule(&mut self, start: usize, end: usize) {
        self.prepare_nested_block_sep();
        self.emit_block_sep(start);
        self.close_all_emitted_inline();
        self.out.push_str("———");
        self.at_item_start = false;
        self.needs_block_sep = true;
        self.last_block_end = end;
    }

    fn end_block(&mut self, end: usize) {
        self.close_all_emitted_inline();
        self.needs_block_sep = !self.out.is_empty();
        self.last_block_end = end;
    }

    fn prepare_nested_block_sep(&mut self) {
        if !self.needs_block_sep
            && !self.at_item_start
            && !self.out.is_empty()
            && !self.out.ends_with('\n')
            && !self.out.ends_with("<blockquote>")
        {
            self.needs_block_sep = true;
        }
    }

    fn emit_block_sep(&mut self, curr_start: usize) {
        if !self.needs_block_sep || self.out.is_empty() || self.out.ends_with("<blockquote>") {
            self.needs_block_sep = false;
            return;
        }
        self.close_all_emitted_inline();
        if has_blank_line_between(self.src, self.last_block_end, curr_start) {
            self.out.push_str("\n\n");
        } else {
            self.out.push('\n');
        }
        self.needs_block_sep = false;
    }

    fn push_list_continuation_indent(&mut self) {
        if !self.list_stack.is_empty() && self.out.ends_with('\n') {
            for _ in 0..self.list_stack.len() {
                self.out.push_str("  ");
            }
        }
    }

    fn emit_text(&mut self, text: &str) {
        if text.is_empty() {
            return;
        }
        self.at_item_start = false;
        self.pending_task_bullet_start = None;
        self.sync_inline_open();
        push_escaped_html(&mut self.out, text);
    }

    fn emit_raw_html(&mut self, raw: &str) {
        let trimmed = raw.trim_end_matches('\n');
        if trimmed.is_empty() {
            return;
        }
        self.emit_text(trimmed);
    }

    fn emit_inline_code(&mut self, code: &str) {
        self.at_item_start = false;
        self.pending_task_bullet_start = None;
        let inside_link = self
            .style_stack
            .iter()
            .any(|s| matches!(s, InlineStyle::Link(_)));
        if inside_link {
            // Telegram forbids nesting `<code>` inside `<a>`; keep the link clickable.
            self.sync_inline_open();
            push_escaped_html(&mut self.out, code);
            return;
        }
        // Telegram forbids nesting `<code>` inside `<b>`/`<i>`/`<s>`; temporarily close them.
        self.close_all_emitted_inline();
        self.out.push_str("<code>");
        push_escaped_html(&mut self.out, code);
        self.out.push_str("</code>");
    }

    fn emit_line_break(&mut self) {
        self.at_item_start = false;
        self.pending_task_bullet_start = None;
        self.out.push('\n');
    }

    fn desired_inline_styles(&self) -> Vec<InlineStyle> {
        let mut desired: Vec<InlineStyle> = Vec::with_capacity(self.style_stack.len());
        for style in &self.style_stack {
            if !desired.iter().any(|existing| existing.is_same_kind(style)) {
                desired.push(style.clone());
            }
        }
        desired
    }

    fn sync_inline_open(&mut self) {
        let desired = self.desired_inline_styles();
        let common = self
            .emitted_styles
            .iter()
            .zip(desired.iter())
            .take_while(|(a, b)| a == b)
            .count();
        for style in self.emitted_styles.drain(common..).rev() {
            style.close_tag(&mut self.out);
        }
        for style in &desired[common..] {
            style.open_tag(&mut self.out);
            self.emitted_styles.push(style.clone());
        }
    }

    fn pop_inline_style(&mut self, kind: &InlineStyle) {
        if let Some(pos) = self.style_stack.iter().rposition(|s| s.is_same_kind(kind)) {
            self.style_stack.remove(pos);
        }
        let desired = self.desired_inline_styles();
        let common = self
            .emitted_styles
            .iter()
            .zip(desired.iter())
            .take_while(|(a, b)| a == b)
            .count();
        for style in self.emitted_styles.drain(common..).rev() {
            style.close_tag(&mut self.out);
        }
    }

    fn close_all_emitted_inline(&mut self) {
        for style in self.emitted_styles.drain(..).rev() {
            style.close_tag(&mut self.out);
        }
    }
}

#[derive(Debug, Clone, Copy)]
enum HtmlToken<'a> {
    OpenTag { raw: &'a str, close: &'static str },
    CloseTag,
    Entity(&'a str),
    Char(char),
}

impl HtmlToken<'_> {
    const fn utf16_len(self) -> usize {
        match self {
            Self::OpenTag { .. } | Self::CloseTag => 0,
            Self::Entity(_) => 1,
            Self::Char(ch) => ch.len_utf16(),
        }
    }
}

fn tokenize_telegram_html(html: &str) -> Vec<HtmlToken<'_>> {
    let mut tokens = Vec::with_capacity(html.len());
    let mut pos = 0usize;
    let bytes = html.as_bytes();
    while pos < bytes.len() {
        let rest = &html[pos..];
        if bytes[pos] == b'<'
            && let Some(rel_end) = rest.find('>')
        {
            let raw = &rest[..=rel_end];
            if raw.starts_with("</") {
                tokens.push(HtmlToken::CloseTag);
            } else {
                tokens.push(HtmlToken::OpenTag {
                    raw,
                    close: closing_tag_for(raw),
                });
            }
            pos += rel_end + 1;
            continue;
        }
        if bytes[pos] == b'&'
            && let Some(entity_len) = scan_html_entity(rest)
        {
            tokens.push(HtmlToken::Entity(&rest[..entity_len]));
            pos += entity_len;
            continue;
        }
        if let Some(ch) = rest.chars().next() {
            tokens.push(HtmlToken::Char(ch));
            pos += ch.len_utf8();
        } else {
            break;
        }
    }
    tokens
}

fn scan_html_entity(rest: &str) -> Option<usize> {
    let limit = rest.len().min(10);
    let semi = rest.get(1..limit)?.find(';')?;
    let name = rest.get(1..=semi)?;
    if !name.is_empty() && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'#') {
        Some(semi + 2)
    } else {
        None
    }
}

fn closing_tag_for(open_tag: &str) -> &'static str {
    let inner = open_tag.trim_start_matches('<').trim_end_matches('>');
    let name = inner.split_whitespace().next().unwrap_or("");
    match name {
        "b" | "strong" => "</b>",
        "i" | "em" => "</i>",
        "s" | "strike" | "del" => "</s>",
        "u" => "</u>",
        "code" => "</code>",
        "pre" => "</pre>",
        "blockquote" => "</blockquote>",
        "a" => "</a>",
        _ => "",
    }
}

fn total_visible_utf16(tokens: &[HtmlToken<'_>]) -> usize {
    tokens.iter().map(|t| t.utf16_len()).sum()
}

#[derive(Debug, Clone, Copy)]
struct SplitPoint {
    emit_end: usize,
    next_start: usize,
}

fn choose_split_point(tokens: &[HtmlToken<'_>], start: usize, budget: usize) -> SplitPoint {
    let min_preferred = budget / 3;
    let mut visible = 0usize;
    let mut scan_end = start;
    let mut best_para: Option<SplitPoint> = None;
    let mut best_line: Option<SplitPoint> = None;
    let mut best_space: Option<SplitPoint> = None;
    let mut prev_newline_idx: Option<usize> = None;

    while scan_end < tokens.len() {
        let len = tokens[scan_end].utf16_len();
        if visible + len > budget {
            break;
        }
        let tok_idx = scan_end;
        visible += len;
        let is_nl = matches!(tokens[tok_idx], HtmlToken::Char('\n'));
        let is_space = matches!(tokens[tok_idx], HtmlToken::Char(' ' | '\t'));
        scan_end += 1;

        if visible >= min_preferred {
            if is_nl && let Some(first_nl) = prev_newline_idx {
                best_para = Some(SplitPoint {
                    emit_end: first_nl,
                    next_start: scan_end,
                });
            } else if is_nl {
                best_line = Some(SplitPoint {
                    emit_end: tok_idx,
                    next_start: scan_end,
                });
            } else if is_space {
                best_space = Some(SplitPoint {
                    emit_end: tok_idx,
                    next_start: scan_end,
                });
            }
        }
        prev_newline_idx = is_nl.then_some(tok_idx);
    }

    if scan_end == start && start < tokens.len() {
        return SplitPoint {
            emit_end: start + 1,
            next_start: start + 1,
        };
    }
    best_para
        .or(best_line)
        .or(best_space)
        .unwrap_or(SplitPoint {
            emit_end: scan_end,
            next_start: scan_end,
        })
}

fn emit_chunk_slice<'a>(
    slice: &[HtmlToken<'a>],
    open_stack: &mut Vec<(&'a str, &'static str)>,
) -> String {
    let mut desired = open_stack.clone();
    let mut emitted: Vec<(&'a str, &'static str)> = Vec::new();
    let mut out = String::new();

    for &tok in slice {
        match tok {
            HtmlToken::OpenTag { raw, close } => {
                if !close.is_empty() {
                    desired.push((raw, close));
                }
            }
            HtmlToken::CloseTag => {
                desired.pop();
                while emitted.len() > desired.len() {
                    if let Some((_, close)) = emitted.pop() {
                        out.push_str(close);
                    }
                }
            }
            HtmlToken::Entity(raw) => {
                sync_chunk_tags(&mut out, &desired, &mut emitted);
                out.push_str(raw);
            }
            HtmlToken::Char(ch) => {
                sync_chunk_tags(&mut out, &desired, &mut emitted);
                out.push(ch);
            }
        }
    }

    for (_, close) in emitted.into_iter().rev() {
        out.push_str(close);
    }
    *open_stack = desired;
    out
}

fn sync_chunk_tags<'a>(
    out: &mut String,
    desired: &[(&'a str, &'static str)],
    emitted: &mut Vec<(&'a str, &'static str)>,
) {
    while emitted.len() < desired.len() {
        let tag = desired[emitted.len()];
        out.push_str(tag.0);
        emitted.push(tag);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn converts_ops_report_markdown_into_valid_telegram_html() {
        let md = "\
Two are running right now: `infra-review` (started 18:02Z) and `issues` (started 18:10Z).

**Production (`infra`, last run 18:02Z):** no problems.
- All 35 prod alarms are OK.
- **#530:** artwork files have no copy outside us-east-1.
- **Access gap:** the `gs-agent-diagnostics` role can't read S3 inventory.

**Weekly report (`infra-retro`):** today's run was a rehearsal.";

        let html = markdown_to_telegram_html(md);
        let expected = "\
Two are running right now: <code>infra-review</code> (started 18:02Z) and <code>issues</code> (started 18:10Z).

<b>Production (</b><code>infra</code><b>, last run 18:02Z):</b> no problems.
• All 35 prod alarms are OK.
• <b>#530:</b> artwork files have no copy outside us-east-1.
• <b>Access gap:</b> the <code>gs-agent-diagnostics</code> role can't read S3 inventory.

<b>Weekly report (</b><code>infra-retro</code><b>):</b> today's run was a rehearsal.";
        assert_eq!(html, expected);
    }

    #[test]
    fn preserves_intraword_underscores_escapes_html_and_handles_inline_styles() {
        assert_eq!(
            markdown_to_telegram_html(
                "Check `gs_agent_diagnostics` and my_var_name with *em*, **strong**, ~~old~~, and <agent[:routine]> & <brief>."
            ),
            "Check <code>gs_agent_diagnostics</code> and my_var_name with <i>em</i>, <b>strong</b>, <s>old</s>, and &lt;agent[:routine]&gt; &amp; &lt;brief&gt;."
        );
        // Inline code wrapped completely in bold emits no empty <b></b> tags.
        assert_eq!(
            markdown_to_telegram_html("**`only-code`**"),
            "<code>only-code</code>"
        );
        // Heading containing bold and inline code does not double-wrap <b> or nest <code> in <b>.
        assert_eq!(
            markdown_to_telegram_html("## **Status** for `gs`\nAll good"),
            "<b>Status for </b><code>gs</code>\nAll good"
        );
    }

    #[test]
    fn converts_links_images_lists_quotes_code_blocks_tables_and_rules() {
        let md = "\
# Summary

1. First item
   - Nested bullet
2. Second item

- [x] Done
- [ ] Pending

> Outer quote
> > Nested quote

```rust
fn main() {
    println!(\"1 < 2 && 3 > 1\");
}
```

| Agent | State |
| --- | --- |
| `gs` | OK |
| `ops` | Idle |

---

See [PR #422](https://github.com/org/repo/pull/422), [`code link`](https://example.com/a?x=1&y=2), [local](crates/fleet-core/src/agent.rs), [xss](javascript:alert(1)), and ![badge](https://example.com/b.png).";

        let html = markdown_to_telegram_html(md);
        assert!(
            html.starts_with("<b>Summary</b>\n\n1. First item\n  • Nested bullet\n2. Second item")
        );
        assert!(html.contains("☑ Done\n☐ Pending"));
        assert!(html.contains("<blockquote>Outer quote\nNested quote</blockquote>"));
        assert!(!html.contains("<blockquote><blockquote>"));
        assert!(html.contains(
            "<pre><code class=\"language-rust\">fn main() {\n    println!(\"1 &lt; 2 &amp;&amp; 3 &gt; 1\");\n}</code></pre>"
        ));
        assert!(html.contains("<pre>Agent | State\n------+------\ngs    | OK\nops   | Idle</pre>"));
        assert!(html.contains("\n\n———\n\n"));
        assert!(html.contains("<a href=\"https://github.com/org/repo/pull/422\">PR #422</a>"));
        assert!(html.contains("<a href=\"https://example.com/a?x=1&amp;y=2\">code link</a>"));
        assert!(html.contains("local (crates/fleet-core/src/agent.rs)"));
        assert!(html.contains(", xss,"));
        assert!(!html.contains("javascript:"));
        assert!(html.contains("<a href=\"https://example.com/b.png\">badge</a>"));
    }

    #[test]
    fn formats_prefixed_notifications_and_questions_without_breaking_block_markdown() {
        let gs = AgentId::new("gs").unwrap();
        assert_eq!(
            format_notification_html(Some(&gs), "Finished with status `completed`.\nAll green."),
            "<b>[gs]</b> Finished with status <code>completed</code>.\nAll green."
        );
        assert_eq!(
            format_notification_html(Some(&gs), "# Weekly Report\n- Item 1"),
            "<b>[gs]</b>\n<b>Weekly Report</b>\n• Item 1"
        );
        assert_eq!(
            format_notification_html(Some(&gs), "- Finding 1\n- Finding 2"),
            "<b>[gs]</b>\n• Finding 1\n• Finding 2"
        );
        assert_eq!(
            format_question_html(Some(&gs), "q123", "Run `deploy` now?\n- Yes\n- No"),
            "<b>[gs] Question (q123):</b>\nRun <code>deploy</code> now?\n• Yes\n• No"
        );
    }

    #[test]
    fn split_telegram_html_preserves_balanced_tags_and_utf16_limits() {
        // Short message stays intact.
        assert_eq!(
            split_telegram_html("<b>hello</b>", 20, 3),
            vec!["<b>hello</b>".to_owned()]
        );

        // Splitting inside a fenced code block closes and reopens both <pre> and <code> without
        // leaving a stray blank line at either boundary.
        let code_html =
            "<pre><code class=\"language-rust\">line1\nline2\nline3\nline4</code></pre>";
        let parts = split_telegram_html(code_html, 12, 5);
        assert_eq!(parts.len(), 2);
        assert_eq!(
            parts[0],
            "<pre><code class=\"language-rust\">line1\nline2</code></pre>"
        );
        assert_eq!(
            parts[1],
            "<pre><code class=\"language-rust\">line3\nline4</code></pre>"
        );

        // Paragraph boundaries split cleanly without trailing/leading blank lines.
        let paras = "<b>First paragraph</b>\n\nSecond paragraph";
        assert_eq!(
            split_telegram_html(paras, 20, 4),
            vec![
                "<b>First paragraph</b>".to_owned(),
                "Second paragraph".to_owned()
            ]
        );

        // Word boundaries split cleanly without trailing/leading spaces.
        assert_eq!(
            split_telegram_html("alpha beta gamma", 11, 4),
            vec!["alpha beta".to_owned(), "gamma".to_owned()]
        );

        // Slash-command help and status lines with pipes and angle brackets stay safe.
        assert_eq!(
            markdown_to_telegram_html(
                "Commands: /status, /run <agent[:routine]>, /send <agent> <brief>"
            ),
            "Commands: /status, /run &lt;agent[:routine]&gt;, /send &lt;agent&gt; &lt;brief&gt;"
        );
        assert_eq!(
            markdown_to_telegram_html("Agents: 2 | Running: 1 | Parked: 0"),
            "Agents: 2 | Running: 1 | Parked: 0"
        );

        // Truncating closes open tags BEFORE appending the truncation marker.
        let bold_long = format!("<b>{}</b>", "a".repeat(60));
        let truncated = split_telegram_html(&bold_long, 25, 2);
        assert_eq!(truncated.len(), 2);
        assert_eq!(truncated[0], format!("<b>{}</b>", "a".repeat(25)));
        assert_eq!(
            truncated[1],
            format!("<b>{}</b>\n…[truncated]", "a".repeat(12))
        );

        // Surrogate-pair emojis count as 2 UTF-16 code units each.
        let emojis = "🚀".repeat(5); // 10 UTF-16 units
        let emoji_chunks = split_telegram_html(&emojis, 6, 4);
        assert_eq!(emoji_chunks, vec!["🚀🚀🚀".to_owned(), "🚀🚀".to_owned()]);
    }

    #[test]
    fn strip_telegram_html_recovers_readable_plain_text() {
        assert_eq!(
            strip_telegram_html(
                "<b>Fallback:</b> use <code>&lt;agent&gt;</code> &amp; &quot;retry&quot;"
            ),
            "Fallback: use <agent> & \"retry\""
        );
    }
}
