import { esc, fmtWhen, copyText } from './state.js';

export function lineSignalSvg(aspect) {
  const top = aspect === 'stop' ? '#D62828' : '#2E3036';
  const low = aspect === 'clear' ? '#22C55E' : '#2E3036';
  return `<svg class="line-signal" viewBox="0 0 30 58" aria-hidden="true">
    <rect x="2" y="1" width="26" height="42" fill="#141517" />
    <circle cx="15" cy="13" r="6.5" fill="${top}"${aspect === 'stop' ? ' class="lamp-lit"' : ''} />
    <circle cx="15" cy="31" r="6.5" fill="${low}"${aspect === 'clear' ? ' class="lamp-lit"' : ''} />
    <rect x="13.5" y="43" width="3" height="15" fill="#141517" />
  </svg>`;
}

export function harnessLogoSvg(harness) {
  const h = String(harness || '').toLowerCase();
  if (h === 'claude') return `<svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M12 1.8l1.2 7.2 5.4-4.9-3.1 6.6 7.3-.4-6.3 3.7 6.3 3.7-7.3-.4 3.1 6.6-5.4-4.9-1.2 7.2-1.2-7.2-5.4 4.9 3.1-6.6-7.3.4 6.3-3.7-6.3-3.7 7.3.4-3.1-6.6 5.4 4.9z"/></svg>`;
  if (h === 'codex') return `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linejoin="round" aria-hidden="true"><path d="M12 3.2a4.2 4.2 0 0 1 3.7 2.2l.4.8 1 .1a4.2 4.2 0 0 1 3.6 5.4l-.3.9.5.8a4.2 4.2 0 0 1-2.8 6.4l-.9.1-.5.8a4.2 4.2 0 0 1-7.4 0l-.5-.8-.9-.1a4.2 4.2 0 0 1-2.8-6.4l.5-.8-.3-.9a4.2 4.2 0 0 1 3.6-5.4l1-.1.4-.8A4.2 4.2 0 0 1 12 3.2Z"/><polygon points="12,8.4 15.1,10.2 15.1,13.8 12,15.6 8.9,13.8 8.9,10.2" stroke-width="1.6"/></svg>`;
  if (h === 'agy') return `<svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M12 2c1.2 5.2 4.8 8.8 10 10-5.2 1.2-8.8 4.8-10 10-1.2-5.2-4.8-8.8-10-10 5.2-1.2 8.8-4.8 10-10z"/></svg>`;
  return `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="square" aria-hidden="true"><path d="M5 7l6 5-6 5"/><path d="M13 17h6"/></svg>`;
}

// Markdown + fenced ```metric parser
export function parseMetricHeader(header, fallback) {
  let title = null, unit = null, target = null;
  const re = /(\w+)=(?:"([^"]*)"|'([^']*)'|(\S+))/g;
  let found = false;
  for (const m of header.matchAll(re)) {
    found = true;
    const k = m[1], v = (m[2] ?? m[3] ?? m[4] ?? '').trim();
    if ((k === 'title' || k === 'name') && v) title = v;
    else if (k === 'unit' && v) unit = v;
    else if (k === 'target' || k === 'goal') {
      const n = Number(v);
      if (Number.isFinite(n)) target = n;
    }
  }
  return { title: title || (!found && header.trim() ? header.trim() : fallback), unit, target };
}

export function parseMetricPoint(line) {
  const t = line.trim();
  if (!t || t.startsWith('#')) return null;
  if (t.includes(',')) {
    const parts = t.split(',');
    const label = parts[0].trim();
    const value = Number((parts[1] || '').trim());
    if (!label || !Number.isFinite(value)) return null;
    return { label, value, note: parts.slice(2).join(',').trim() || null };
  }
  if (t.includes(':')) {
    const idx = t.indexOf(':');
    const label = t.slice(0, idx).trim();
    const value = Number(t.slice(idx + 1).trim());
    if (!label || !Number.isFinite(value)) return null;
    return { label, value, note: null };
  }
  const toks = t.split(/\s+/);
  if (toks.length >= 2 && Number.isFinite(Number(toks[1]))) {
    return { label: toks[0], value: Number(toks[1]), note: toks.slice(2).join(' ') || null };
  }
  return null;
}

export function renderInlineMd(raw) {
  let s = esc(raw);
  s = s.replace(/`([^`]+)`/g, '<code>$1</code>');
  s = s.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
  s = s.replace(/(^|[\s(])\*([^*\n]+)\*(?=[\s.,;:!?)]|$)/g, '$1<em>$2</em>');
  s = s.replace(/\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g, '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>');
  // Avoid swallowing trailing sentence punctuation on bare URLs
  s = s.replace(/(^|[\s(])(https?:\/\/[^\s<)]+?)([.,;:!?]*)(?=[\s<)]|$)/g, '$1<a href="$2" target="_blank" rel="noopener noreferrer">$2</a>$3');
  return s;
}

export function renderMarkdown(text, { embedCharts = true, sourcePath = '' } = {}) {
  const lines = String(text || '').replace(/\r\n/g, '\n').split('\n');
  const out = [];
  let inCode = false, codeLang = '', codeBuf = [];
  let listType = null; // 'ul' | 'ol' | null
  let tableBuf = [];

  const closeList = () => { if (listType) { out.push(`</${listType}>`); listType = null; } };
  const flushTable = () => {
    if (!tableBuf.length) return;
    const rows = tableBuf.map((r) => r.replace(/^\||\|$/g, '').split('|').map((c) => c.trim()));
    if (rows.length >= 2 && rows[1].every((c) => /^:?-{2,}:?$/.test(c))) {
      const head = `<thead><tr>${rows[0].map((c) => `<th>${renderInlineMd(c)}</th>`).join('')}</tr></thead>`;
      const body = rows.slice(2).map((r) => `<tr>${r.map((c) => `<td>${renderInlineMd(c)}</td>`).join('')}</tr>`).join('');
      out.push(`<table>${head}<tbody>${body}</tbody></table>`);
    } else {
      for (const r of rows) out.push(`<p>${renderInlineMd(r.join(' | '))}</p>`);
    }
    tableBuf = [];
  };

  for (const line of lines) {
    const t = line.trim();
    if (!inCode && t.startsWith('```')) {
      closeList(); flushTable();
      inCode = true;
      codeLang = t.slice(3).trim();
      codeBuf = [];
      continue;
    }
    if (inCode && t === '```') {
      if (embedCharts && (codeLang === 'metric' || codeLang.startsWith('metric '))) {
        const meta = parseMetricHeader(codeLang.slice(6).trim(), sourcePath || 'Metric');
        const points = codeBuf.map(parseMetricPoint).filter(Boolean);
        if (points.length) {
          out.push(renderMetricCardHtml({ title: meta.title, unit: meta.unit, target: meta.target, path: sourcePath, points }));
        } else {
          out.push(`<div class="code-wrap"><pre><code>${esc(codeBuf.join('\n'))}</code></pre></div>`);
        }
      } else {
        const codeText = codeBuf.join('\n');
        out.push(`<div class="code-wrap"><button class="btn-dark code-copy" type="button" data-copy-code="${esc(codeText)}">Copy</button><pre><code>${esc(codeText)}</code></pre></div>`);
      }
      inCode = false; codeLang = ''; codeBuf = [];
      continue;
    }
    if (inCode) { codeBuf.push(line); continue; }
    if (/^\|.+\|$/.test(t)) { closeList(); tableBuf.push(t); continue; }
    flushTable();
    if (!t) { closeList(); continue; }
    const h = t.match(/^(#{1,4})\s+(.*)$/);
    if (h) { closeList(); const lvl = Math.min(4, Math.max(2, h[1].length + 1)); out.push(`<h${lvl}>${renderInlineMd(h[2])}</h${lvl}>`); continue; }
    const bq = t.match(/^>\s?(.*)$/);
    if (bq) { closeList(); out.push(`<blockquote>${renderInlineMd(bq[1])}</blockquote>`); continue; }
    const ul = t.match(/^[-*]\s+(.*)$/);
    if (ul) {
      if (listType !== 'ul') { closeList(); out.push('<ul>'); listType = 'ul'; }
      out.push(`<li>${renderInlineMd(ul[1])}</li>`);
      continue;
    }
    const ol = t.match(/^\d+\.\s+(.*)$/);
    if (ol) {
      if (listType !== 'ol') { closeList(); out.push('<ol>'); listType = 'ol'; }
      out.push(`<li>${renderInlineMd(ol[1])}</li>`);
      continue;
    }
    closeList();
    out.push(`<p>${renderInlineMd(t)}</p>`);
  }
  closeList();
  flushTable();
  if (inCode && codeBuf.length) {
    out.push(`<div class="code-wrap"><pre><code>${esc(codeBuf.join('\n'))}</code></pre></div>`);
  }
  return `<div class="md-prose">${out.join('')}</div>`;
}

export function wireCopyAndCharts(root) {
  root.querySelectorAll('[data-copy-code]').forEach((b) => {
    b.addEventListener('click', (e) => { e.stopPropagation(); copyText(b.dataset.copyCode, 'Copied code'); });
  });
  root.querySelectorAll('.metric-panel').forEach((card) => {
    const readout = card.querySelector('[data-chart-readout]');
    if (!readout) return;
    const orig = readout.innerHTML;
    card.querySelectorAll('.spark-hit').forEach((hit) => {
      const show = () => {
        const note = hit.dataset.ptNote ? ` · ${hit.dataset.ptNote}` : '';
        readout.innerHTML = `<span style="color:var(--ink);font-weight:700">${esc(hit.dataset.ptLabel)}${esc(note)}</span><span style="font-weight:700">${esc(hit.dataset.ptVal)}${hit.dataset.ptUnit ? ` ${esc(hit.dataset.ptUnit)}` : ''}</span>`;
      };
      hit.addEventListener('mouseenter', show);
      hit.addEventListener('focus', show);
    });
    card.addEventListener('mouseleave', () => { readout.innerHTML = orig; });
  });
}

export function highlightJson(value) {
  const json = JSON.stringify(value, null, 2) ?? '';
  return esc(json).replace(/(&quot;(?:[^&]|&(?!quot;))*?&quot;)(\s*:)?|\b(true|false|null)\b|\b(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)\b/g, (_m, str, colon, bool, num) => {
    if (str) return colon ? `<span class="k">${str}</span>${colon}` : `<span class="s">${str}</span>`;
    if (bool) return `<span class="b">${bool}</span>`;
    return `<span class="n">${num}</span>`;
  });
}

export function renderMetricCardHtml(chart) {
  const pts = chart.points || [];
  if (!pts.length) return '';
  const latest = pts[pts.length - 1];
  const vals = pts.map((p) => p.value);
  const unit = chart.unit || '';
  const unitSp = unit ? ` ${unit}` : '';
  const minRaw = Math.min(...vals, ...(chart.target != null ? [chart.target] : []));
  const maxRaw = Math.max(...vals, ...(chart.target != null ? [chart.target] : []));
  const pad = (maxRaw - minRaw) * 0.08 || 1;
  const min = minRaw - pad, span = (maxRaw + pad - min) || 1;
  const x0 = 10, x1 = 350, yTop = 12, yBot = 72;
  const coords = pts.map((p, i) => ({
    x: pts.length === 1 ? 180 : x0 + (i / (pts.length - 1)) * (x1 - x0),
    y: yBot - ((p.value - min) / span) * (yBot - yTop),
    pt: p,
  }));
  const poly = coords.map((c) => `${c.x.toFixed(1)},${c.y.toFixed(1)}`).join(' ');
  let len = 0;
  for (let i = 1; i < coords.length; i++) len += Math.hypot(coords[i].x - coords[i - 1].x, coords[i].y - coords[i - 1].y);
  const last = coords[coords.length - 1];

  // Reserve Signal Red strictly for target breaches; healthy endpoints stay Carbon Ink
  const isCeilingMetric = /ms|sec|s\b|kb|mb|gb|cost|\$|err|lag|fail|latency|size/i.test(`${unit} ${chart.title}`);
  const breached = chart.target != null && Number.isFinite(chart.target)
    ? (isCeilingMetric ? latest.value > chart.target : latest.value < chart.target)
    : false;
  const endColor = breached ? '#D62828' : '#141517';

  let target = '';
  if (chart.target != null && Number.isFinite(chart.target)) {
    const ty = yBot - ((chart.target - min) / span) * (yBot - yTop);
    const placeLeft = Math.abs(coords[0].y - ty) >= Math.abs(last.y - ty);
    const tx = placeLeft ? x0 + 2 : x1 - 2;
    const anchor = placeLeft ? 'start' : 'end';
    const labelY = ty < 22 ? ty + 11 : ty - 4;
    target = `
      <line x1="${x0}" y1="${ty.toFixed(1)}" x2="${x1}" y2="${ty.toFixed(1)}" stroke="#1D4ED8" stroke-width="1.2" stroke-dasharray="4 3" />
      <text x="${tx}" y="${labelY.toFixed(1)}" text-anchor="${anchor}" font-family="SF Mono, monospace" font-size="9.5" fill="#1D4ED8">TARGET ${esc(chart.target)}${esc(unit)}</text>`;
  }

  const hitDots = coords.map((c) => {
    const lbl = /^\d{4}-\d\d-\d\dT/.test(c.pt.label) ? fmtWhen(c.pt.label) : c.pt.label;
    return `<circle class="spark-hit" tabindex="0" cx="${c.x.toFixed(1)}" cy="${c.y.toFixed(1)}" r="7" fill="transparent"
      data-pt-label="${esc(lbl)}" data-pt-val="${esc(c.pt.value)}" data-pt-unit="${esc(unit)}" data-pt-note="${esc(c.pt.note || '')}" />`;
  }).join('');

  const delta = pts.length > 1 ? latest.value - pts[0].value : null;
  const deltaStr = delta == null ? 'baseline' : `${delta >= 0 ? '+' : ''}${Number(delta.toFixed(2))}${unitSp}`;
  const latestLabel = /^\d{4}-\d\d-\d\dT/.test(latest.label) ? fmtWhen(latest.label) : latest.label;
  return `
    <article class="metric-panel">
      <div class="metric-top"><div class="metric-name" title="${esc(chart.title)}">${esc(chart.title)}</div><div class="metric-latest">${esc(latest.value)}<span class="muted" style="font-size:12px;margin-left:3px">${esc(unit)}</span></div></div>
      <div class="metric-readout" data-chart-readout><span>${esc(latestLabel)}${latest.note ? ` · ${esc(latest.note)}` : ''}</span><span>${esc(deltaStr)}</span></div>
      <svg class="spark-svg" viewBox="0 0 360 84" role="img" aria-label="${esc(chart.title)} trend">
        <line x1="${x0}" y1="14" x2="${x1}" y2="14" stroke="#E5E5DF" /><line x1="${x0}" y1="43" x2="${x1}" y2="43" stroke="#E5E5DF" /><line x1="${x0}" y1="72" x2="${x1}" y2="72" stroke="#E5E5DF" />
        ${target}
        <polyline class="spark-line" style="--line-len:${Math.max(12, Math.ceil(len + 4))}" fill="none" stroke="#141517" stroke-width="1.8" points="${poly}" />
        <rect class="spark-end" x="${(last.x - 3.2).toFixed(1)}" y="${(last.y - 3.2).toFixed(1)}" width="6.4" height="6.4" fill="${endColor}" />
        ${hitDots}
      </svg>
      <div class="metric-foot"><span>min ${Math.min(...vals)}${esc(unitSp)} · max ${Math.max(...vals)}${esc(unitSp)} · ${pts.length} pts</span><span>${esc(chart.path || '')}</span></div>
    </article>`;
}
