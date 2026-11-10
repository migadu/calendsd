// A minimal, namespace-aware stand-in for the browser's DOMParser, for tests
// that need dav.js to parse a multistatus under plain node (which has none).
// It covers exactly what dav.js reads off a parsed document — namespaceURI,
// localName, children, textContent, firstElementChild, getAttribute,
// getElementsByTagNameNS and the parsererror probe — for well-formed XML with
// prefixed or default namespaces. Not a general XML parser: no DTDs, no
// processing instructions beyond the prolog, no malformed-input recovery.

const ENTITIES = { '&lt;': '<', '&gt;': '>', '&quot;': '"', '&apos;': "'", '&amp;': '&' };
const decode = s => s.replace(/&(?:lt|gt|quot|apos|amp);/g, m => ENTITIES[m]);

class El {
  constructor(namespaceURI, localName, attrs, scope) {
    this.namespaceURI = namespaceURI;
    this.localName = localName;
    this.attrs = attrs;
    this.scope = scope;      // prefix → namespace URI in effect here
    this.children = [];
    this.text = '';
  }
  get textContent() { return this.text + this.children.map(c => c.textContent).join(''); }
  get firstElementChild() { return this.children[0] ?? null; }
  getAttribute(name) { return this.attrs[name] ?? null; }
  getElementsByTagNameNS(ns, local, out = []) {
    for (const c of this.children) {
      if (c.namespaceURI === ns && c.localName === local) out.push(c);
      c.getElementsByTagNameNS(ns, local, out);
    }
    return out;
  }
}

export function parseXML(text) {
  const root = { children: [], scope: {} };
  const stack = [root];
  const re = /<\?[\s\S]*?\?>|<!--[\s\S]*?-->|<!\[CDATA\[([\s\S]*?)\]\]>|<\/([^>\s]+)\s*>|<([^>\s/]+)((?:\s+[^\s=/>]+\s*=\s*(?:"[^"]*"|'[^']*'))*)\s*(\/?)>|([^<]+)/g;
  let m;
  while ((m = re.exec(text))) {
    const top = stack[stack.length - 1];
    if (m[1] != null) top.text += m[1];
    else if (m[2]) stack.pop();
    else if (m[3]) {
      const attrs = {};
      const scope = { ...top.scope };
      for (const a of m[4].matchAll(/([^\s=]+)\s*=\s*(?:"([^"]*)"|'([^']*)')/g)) {
        const value = decode(a[2] ?? a[3]);
        if (a[1] === 'xmlns') scope[''] = value;
        else if (a[1].startsWith('xmlns:')) scope[a[1].slice(6)] = value;
        else attrs[a[1]] = value;
      }
      const [prefix, local] = m[3].includes(':') ? m[3].split(':') : ['', m[3]];
      const el = new El(scope[prefix] ?? null, local, attrs, scope);
      top.children.push(el);
      if (!m[5]) stack.push(el);
    } else if (m[6] != null && top !== root) top.text += decode(m[6]);
  }
  return { documentElement: root.children[0] ?? null, querySelector: () => null };
}

// installDOMParser puts the stub on globalThis; the returned function removes
// it again (call it from afterEach).
export function installDOMParser() {
  globalThis.DOMParser = class { parseFromString(text) { return parseXML(text); } };
  return () => { delete globalThis.DOMParser; };
}
