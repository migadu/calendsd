// escape.js — the escaping core shared by the HTML (dom.js) and XML (dav.js)
// template tags. Both markups escape the same metacharacters and want the
// same interpolation semantics (escape by default, Raw passes through,
// arrays flatten, null/booleans vanish), so the mechanism lives once in this
// dependency-free leaf and each layer wraps it in its own tag.

const ESC = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' };
export function esc(s) {
  return String(s).replace(/[&<>"]/g, ch => ESC[ch]);
}

// Escaping keeps a value from breaking out of its attribute, but an href or
// src is itself an instruction to the browser: href="javascript:…" runs
// script when clicked, and a src that points at another server fetches from
// it. Event links, attachments, contact websites and photos are data, and on
// a shared calendar they are data somebody else wrote, so the two helpers
// below decide what may be used as a link or an image at all.

// safeUrl returns url if it may be used as a link target: an absolute URL
// whose scheme is one of `schemes`. Anything else, including a scheme hidden
// behind control characters, gives ''. Callers show the value as text then.
export function safeUrl(url, schemes = ['http', 'https', 'mailto', 'tel']) {
  const s = String(url ?? '').trim();
  const m = /^([a-z][a-z0-9+.-]*):/i.exec(s);
  return m && schemes.includes(m[1].toLowerCase()) ? s : '';
}

// safeImageSrc returns src if it is an embedded bitmap (a base64 data: URL
// of a raster image type), '' otherwise. A photo given as a URL is not
// loaded: displaying a contact would tell a third-party server who is
// looking at it, and when.
export function safeImageSrc(src) {
  const s = String(src ?? '');
  return /^data:image\/(png|jpe?g|gif|webp|bmp);base64,[a-z0-9+/=\s]*$/i.test(s) ? s : '';
}

// safeDownloadType returns a media type an inline attachment may be offered
// under. The type comes from the event (FMTTYPE); one a browser would render
// as a document or run (HTML, SVG, XML, scripts) is replaced by the opaque
// default, so the attachment can only be saved, never opened as a page.
export function safeDownloadType(type) {
  const t = String(type ?? '').trim().toLowerCase();
  if (!/^[a-z0-9][a-z0-9.+-]*\/[a-z0-9][a-z0-9.+-]*$/.test(t)) return 'application/octet-stream';
  if (/html|xml|svg|script|ecmascript/.test(t)) return 'application/octet-stream';
  return t;
}

// Raw wraps a string of markup that must NOT be escaped again. toString()
// returns the markup so a Raw can also be used where a string is expected
// (innerHTML assignments, request bodies, string concatenation).
export class Raw {
  constructor(s) { this.markup = s; }
  toString() { return this.markup; }
}

// raw marks already-safe markup for interpolation. Reach for it only when the
// markup genuinely cannot be produced by a tag — every raw() call site is a
// place a reviewer must check by hand.
export const raw = s => new Raw(String(s));

function part(v) {
  if (v == null || typeof v === 'boolean') return '';
  if (typeof v === 'number') return String(v);   // fast path for geometry values
  if (v instanceof Raw) return v.markup;
  if (Array.isArray(v)) return v.map(part).join('');
  return esc(v);
}

// render evaluates a tagged template with escape-by-default interpolation.
export function render(strings, values) {
  let out = strings[0];
  for (let i = 0; i < values.length; i++) out += part(values[i]) + strings[i + 1];
  return out;
}
