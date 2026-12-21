package browser

import (
	"fmt"
	"strings"
)

// RefElement describes an interactive DOM element annotated with @1, @2, ...
type RefElement struct {
	Ref      string `json:"ref"`
	Tag      string `json:"tag"`
	Role     string `json:"role,omitempty"`
	Name     string `json:"name,omitempty"`
	Type     string `json:"type,omitempty"`
	Value    string `json:"value,omitempty"`
	Href     string `json:"href,omitempty"`
	Checked  bool   `json:"checked,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
}

// SnapshotResult is the compact semantic page snapshot returned to the LLM.
type SnapshotResult struct {
	Page     string       `json:"page"`
	Title    string       `json:"title"`
	URL      string       `json:"url"`
	Text     string       `json:"text"`
	Elements []RefElement `json:"elements"`
}

// Format renders SnapshotResult into a concise, token-efficient view for the agent.
func (s SnapshotResult) Format() string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Page: %s | Title: %s | URL: %s\n", s.Page, s.Title, s.URL))
	if len(s.Elements) > 0 {
		sb.WriteString(fmt.Sprintf("\nInteractive elements (%d):\n", len(s.Elements)))
		for _, el := range s.Elements {
			role := el.Role
			if role == "" {
				role = el.Tag
			}
			line := fmt.Sprintf("[%s] %s", el.Ref, role)
			if el.Type != "" && el.Type != el.Tag {
				line += "(" + el.Type + ")"
			}
			if el.Name != "" {
				line += fmt.Sprintf(" %q", el.Name)
			}
			if el.Value != "" {
				line += fmt.Sprintf(" value=%q", el.Value)
			}
			if el.Checked {
				line += " [checked]"
			}
			if el.Disabled {
				line += " [disabled]"
			}
			if el.Href != "" {
				href := el.Href
				if len(href) > 80 {
					href = href[:80] + "…"
				}
				line += " -> " + href
			}
			sb.WriteString(line + "\n")
		}
	} else {
		sb.WriteString("\nInteractive elements (0)\n")
	}
	if strings.TrimSpace(s.Text) != "" {
		sb.WriteString("\nVisible text:\n")
		sb.WriteString(strings.TrimSpace(s.Text))
		sb.WriteString("\n")
	}
	return sb.String()
}

func snapshotJS(maxChars int) string {
	if maxChars <= 0 {
		maxChars = 4000
	}
	return fmt.Sprintf(`(() => {
  const MAX_REFS = 150;
  const MAX_CHARS = %d;
  const refs = Object.create(null);
  window.__pigoRefs = refs;
  const elements = [];

  const INTERACTIVE = 'a[href],button,input,textarea,select,summary,[role="button"],[role="link"],[role="textbox"],[role="searchbox"],[role="combobox"],[role="checkbox"],[role="radio"],[role="switch"],[role="tab"],[role="menuitem"],[contenteditable="true"],[onclick]';

  function isVisible(el) {
    if (!el || el.nodeType !== 1) return false;
    const style = (el.ownerDocument.defaultView || window).getComputedStyle(el);
    if (!style || style.display === 'none' || style.visibility === 'hidden' || parseFloat(style.opacity || '1') === 0) {
      return false;
    }
    if (el.offsetWidth === 0 && el.offsetHeight === 0 && el.getClientRects().length === 0) {
      return false;
    }
    return true;
  }

  function clean(s, maxLen) {
    if (!s) return '';
    s = String(s).replace(/\s+/g, ' ').trim();
    return s.length > maxLen ? s.slice(0, maxLen) + '…' : s;
  }

  function getLabel(el) {
    const aria = el.getAttribute && el.getAttribute('aria-label');
    if (aria) return clean(aria, 80);
    const labelled = el.getAttribute && el.getAttribute('aria-labelledby');
    if (labelled) {
      const target = (el.ownerDocument || document).getElementById(labelled);
      if (target) return clean(target.innerText || target.textContent, 80);
    }
    if (el.id) {
      const lbl = (el.ownerDocument || document).querySelector('label[for="' + el.id.replace(/"/g, '\\"') + '"]');
      if (lbl) return clean(lbl.innerText || lbl.textContent, 80);
    }
    const ph = el.getAttribute && el.getAttribute('placeholder');
    const title = el.getAttribute && el.getAttribute('title');
    const alt = el.getAttribute && el.getAttribute('alt');
    const txt = clean(el.innerText || el.textContent, 80);
    return txt || clean(ph || title || alt || el.name || '', 80);
  }

  function walk(root) {
    if (!root || elements.length >= MAX_REFS) return;
    let nodes;
    try {
      nodes = root.querySelectorAll('*');
    } catch (_) {
      return;
    }
    for (const el of nodes) {
      if (elements.length >= MAX_REFS) break;
      let match = false;
      try { match = el.matches(INTERACTIVE); } catch (_) {}
      if (match && isVisible(el)) {
        const ref = '@' + (elements.length + 1);
        refs[ref] = el;
        try { el.setAttribute('data-pigo-ref', ref); } catch (_) {}
        const tag = (el.tagName || '').toLowerCase();
        const type = tag === 'input' ? ((el.getAttribute('type') || 'text').toLowerCase()) : '';
        let val = '';
        if (tag === 'input' || tag === 'textarea' || tag === 'select') {
          val = type === 'password' ? '***' : clean(el.value || '', 60);
        }
        const entry = {
          ref,
          tag,
          role: clean(el.getAttribute('role') || '', 24),
          name: getLabel(el),
          type,
          value: val,
          href: tag === 'a' ? clean(el.getAttribute('href') || '', 120) : '',
          checked: !!el.checked,
          disabled: !!el.disabled
        };
        elements.push(entry);
      }
      if (el.shadowRoot) {
        walk(el.shadowRoot);
      }
      if (el.tagName && el.tagName.toLowerCase() === 'iframe') {
        try {
          if (el.contentDocument && el.contentDocument.documentElement) {
            walk(el.contentDocument);
          }
        } catch (_) {}
      }
    }
  }

  walk(document);

  let text = '';
  try {
    text = (document.body && (document.body.innerText || document.body.textContent)) || '';
  } catch (_) {}
  text = text.replace(/\r/g, '').replace(/[ \t]+\n/g, '\n').replace(/\n{3,}/g, '\n\n').trim();
  if (text.length > MAX_CHARS) {
    text = text.slice(0, MAX_CHARS) + '\n... [truncated]';
  }

  return {
    title: clean(document.title || '', 120),
    url: location.href,
    text,
    elements
  };
})()`, maxChars)
}

const resolveElemJS = `
  function resolveElem(t) {
    if (!t) return null;
    if (window.__pigoRefs && window.__pigoRefs[t]) return window.__pigoRefs[t];
    try {
      const esc = t.replace(/"/g, '\\"');
      const byAttr = document.querySelector('[data-pigo-ref="' + esc + '"]');
      if (byAttr) return byAttr;
    } catch (_) {}
    function search(root) {
      let found = null;
      try { found = root.querySelector(t); } catch (_) {}
      if (found) return found;
      let all = [];
      try { all = root.querySelectorAll('*'); } catch (_) {}
      for (const el of all) {
        if (el.shadowRoot) {
          found = search(el.shadowRoot);
          if (found) return found;
        }
      }
      return null;
    }
    return search(document);
  }
`

func clickJS(target string) string {
	return fmt.Sprintf(`(() => {
  %s
  const el = resolveElem(%q);
  if (!el) return { ok: false, error: 'element not found: ' + %q };
  el.scrollIntoView({ block: 'center', inline: 'center' });
  try { el.focus(); } catch (_) {}
  const view = el.ownerDocument.defaultView || window;
  for (const ev of ['pointerdown', 'mousedown', 'pointerup', 'mouseup']) {
    try { el.dispatchEvent(new view.MouseEvent(ev, { bubbles: true, cancelable: true, view })); } catch (_) {}
  }
  el.click();
  return { ok: true, tag: (el.tagName || '').toLowerCase(), text: (el.innerText || el.value || '').trim().slice(0, 60) };
})()`, resolveElemJS, target, target)
}

func fillJS(target, value string) string {
	return fmt.Sprintf(`(() => {
  %s
  const el = resolveElem(%q);
  if (!el) return { ok: false, error: 'element not found: ' + %q };
  el.scrollIntoView({ block: 'center', inline: 'center' });
  try { el.focus(); } catch (_) {}
  const tag = (el.tagName || '').toLowerCase();
  const val = %q;
  const view = el.ownerDocument.defaultView || window;
  if (tag === 'input' || tag === 'textarea') {
    const proto = tag === 'input' ? view.HTMLInputElement.prototype : view.HTMLTextAreaElement.prototype;
    const desc = Object.getOwnPropertyDescriptor(proto, 'value');
    if (desc && desc.set) {
      desc.set.call(el, val);
    } else {
      el.value = val;
    }
    el.dispatchEvent(new view.Event('input', { bubbles: true }));
    el.dispatchEvent(new view.Event('change', { bubbles: true }));
    return { ok: true, tag, filled: true };
  }
  if (el.isContentEditable || el.getAttribute('contenteditable') === 'true') {
    el.textContent = val;
    el.dispatchEvent(new view.Event('input', { bubbles: true }));
    el.dispatchEvent(new view.Event('change', { bubbles: true }));
    return { ok: true, tag, contenteditable: true };
  }
  return { ok: false, error: 'element is not editable: ' + tag };
})()`, resolveElemJS, target, target, value)
}

func selectJS(target, value string) string {
	return fmt.Sprintf(`(() => {
  %s
  const el = resolveElem(%q);
  if (!el) return { ok: false, error: 'element not found: ' + %q };
  if ((el.tagName || '').toLowerCase() !== 'select') return { ok: false, error: 'element is not a <select>' };
  const want = %q;
  let matched = false;
  for (const opt of el.options) {
    if (opt.value === want || (opt.text || '').trim() === want) {
      el.value = opt.value;
      matched = true;
      break;
    }
  }
  if (!matched) return { ok: false, error: 'option not found: ' + want };
  const view = el.ownerDocument.defaultView || window;
  el.dispatchEvent(new view.Event('input', { bubbles: true }));
  el.dispatchEvent(new view.Event('change', { bubbles: true }));
  return { ok: true, value: el.value };
})()`, resolveElemJS, target, target, value)
}

func scrollJS(target, direction string, pixels int) string {
	if pixels <= 0 {
		pixels = 700
	}
	dir := strings.ToLower(strings.TrimSpace(direction))
	if dir == "" {
		dir = "down"
	}
	return fmt.Sprintf(`(() => {
  %s
  const dir = %q;
  const px = %d;
  const t = %q;
  const el = t ? resolveElem(t) : null;
  if (el) {
    if (dir === 'top') el.scrollTop = 0;
    else if (dir === 'bottom') el.scrollTop = el.scrollHeight;
    else if (dir === 'up') el.scrollBy(0, -px);
    else el.scrollBy(0, px);
    return { ok: true, scrollTop: Math.round(el.scrollTop) };
  }
  if (dir === 'top') window.scrollTo(0, 0);
  else if (dir === 'bottom') window.scrollTo(0, document.documentElement.scrollHeight || document.body.scrollHeight || 0);
  else if (dir === 'up') window.scrollBy(0, -px);
  else window.scrollBy(0, px);
  return { ok: true, scrollY: Math.round(window.scrollY) };
})()`, resolveElemJS, dir, pixels, target)
}

func elementVisibleJS(target string) string {
	return fmt.Sprintf(`(() => {
  %s
  const el = resolveElem(%q);
  if (!el) return false;
  const style = (el.ownerDocument.defaultView || window).getComputedStyle(el);
  if (!style || style.display === 'none' || style.visibility === 'hidden') return false;
  return el.offsetWidth > 0 || el.offsetHeight > 0 || el.getClientRects().length > 0;
})()`, resolveElemJS, target)
}
