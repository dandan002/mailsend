// The dashboard works without this; it makes it nicer.
(() => {
  const on = (type, selector, fn) => document.addEventListener(type, (e) => { const el = e.target.closest?.(selector); if (el) fn(el, e); });

  // Times are shown in the reader's zone from the next page on.
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  if (zone && !document.cookie.includes(`tz=${encodeURIComponent(zone)}`)) document.cookie = `tz=${encodeURIComponent(zone)}; path=/dashboard; max-age=31536000; samesite=lax`;

  // On a phone the menu scrolls sideways; start with where we are in view.
  // It fades at the edge while there's more that way.
  const menu = document.querySelector("nav[aria-label=Dashboard]"), here = menu?.querySelector("[aria-current=page]");
  if (menu) {
    const more = () => menu.classList.toggle("more", menu.scrollLeft + menu.clientWidth < menu.scrollWidth - 8);
    if (here && menu.scrollWidth > menu.clientWidth) menu.scrollLeft = here.offsetLeft - menu.clientWidth / 2 + here.offsetWidth / 2;
    menu.addEventListener("scroll", more, { passive: true }); addEventListener("resize", more); more();
  }

  const say = (text) => { const s = document.getElementById("said"); if (s) { s.textContent = ""; setTimeout(() => (s.textContent = text), 50); } };

  // A note is said once: not again when the page is reloaded.
  if (location.search.includes("ok=")) { const u = new URL(location); u.searchParams.delete("ok"); history.replaceState(null, "", u); }
  // So is a secret. Reloading would make another.
  const once = document.querySelector("[data-shown]");
  if (once) history.replaceState(null, "", once.dataset.shown);

  on("click", "[data-copy]", async (b) => {
    let ok = true;
    try { await navigator.clipboard.writeText(b.dataset.copy); } catch {
      // Without https there's no clipboard to write to, so the old way.
      const t = document.createElement("textarea"); t.value = b.dataset.copy; t.className = "sr"; (b.closest("dialog") || document.body).append(t); t.select(); ok = document.execCommand("copy"); t.remove(); b.focus();
    }
    say(ok ? "Copied" : "Couldn't copy. Select it and copy it yourself.");
    if (!ok) return;
    b.classList.add("copied"); setTimeout(() => b.classList.remove("copied"), 1600);
  });

  on("click", "[data-open]", (b) => document.getElementById(b.dataset.open)?.showModal());
  on("click", "[data-close]", (b) => b.closest("dialog").close());
  on("click", "dialog", (d, e) => { if (e.target === d) d.close(); });
  for (const d of document.querySelectorAll("dialog[open]")) { d.close(); d.showModal(); }

  on("submit", "form[data-confirm]", (f, e) => { if (!confirm(f.dataset.confirm)) e.preventDefault(); });
  on("submit", "form", (f, e) => {
    const b = e.submitter;
    if (e.defaultPrevented || f.method !== "post") return;
    // Pressing twice shouldn't do it twice.
    if (f.dataset.sent) return e.preventDefault();
    f.dataset.sent = "1";
    if (b?.dataset.busy) setTimeout(() => { b.textContent = b.dataset.busy; b.disabled = true; });
  });
  addEventListener("pageshow", () => { for (const f of document.querySelectorAll("form[data-sent]")) delete f.dataset.sent; });
  on("change", "form[data-auto] select", (s) => s.form.requestSubmit());

  // A whole row is a link, without getting in the way of selecting text or the links in it.
  on("click", "tr[data-href]", (tr, e) => { if (!e.target.closest("a, button") && !String(getSelection())) (e.metaKey || e.ctrlKey ? open(tr.dataset.href) : (location.href = tr.dataset.href)); });

  on("input", "[data-preview]", (i) => { for (const b of document.querySelectorAll("[data-domain]")) b.textContent = i.value.trim().toLowerCase().replace(/^https?:\/\//, "").split("/")[0] || i.placeholder; });

  for (const box of document.querySelectorAll("[data-tabs]")) {
    const show = (name) => {
      for (const t of box.querySelectorAll("[data-tab]")) { t.setAttribute("aria-selected", t.dataset.tab === name); t.tabIndex = t.dataset.tab === name ? 0 : -1; }
      for (const p of box.querySelectorAll("[data-panel]")) p.hidden = p.dataset.panel !== name;
    };
    show(box.querySelector("[data-tab]").dataset.tab);
    box.addEventListener("click", (e) => { const t = e.target.closest("[data-tab]"); if (t) show(t.dataset.tab); });
    box.addEventListener("keydown", (e) => {
      const tabs = [...box.querySelectorAll("[data-tab]")], at = tabs.indexOf(e.target);
      if (at < 0 || !["ArrowLeft", "ArrowRight"].includes(e.key)) return;
      const next = tabs[(at + (e.key === "ArrowRight" ? 1 : tabs.length - 1)) % tabs.length]; show(next.dataset.tab); next.focus();
    });
  }

  // Changes only what's different, so nobody loses their place or what they'd selected.
  const update = (was, now) => {
    if (was.isEqualNode(now)) return;
    const a = [...was.childNodes], b = [...now.childNodes];
    if (was.nodeType !== 1 || was.nodeName !== now.nodeName || a.length !== b.length) return was.replaceWith(now);
    for (const x of now.attributes) if (was.getAttribute(x.name) !== x.value) was.setAttribute(x.name, x.value);
    a.forEach((n, i) => update(n, b[i]));
  };

  // Something's on its way: look again until it's settled.
  if (document.querySelector("[data-wait]")) {
    let left = 30;
    const again = async () => {
      if (!document.hidden) {
        try { const r = await fetch(location.href); if (r.ok && !(await r.text()).includes("data-wait")) return location.reload(); } catch {}
        left--;
      }
      if (left > 0) setTimeout(again, 2000);
    };
    setTimeout(again, 1000);
  }

  // DNS records: looked up now, then every few seconds while the page is being watched and something's missing.
  const poll = document.querySelector("[data-poll]");
  if (poll) {
    let tries = 0;
    const look = async () => {
      if (document.hidden) return setTimeout(look, 2000);
      try {
        const r = await fetch(poll.dataset.poll, { headers: { "X-Part": "records" } });
        if (r.redirected || r.headers.get("X-Reload")) return location.reload();
        if (r.ok) {
          const now = document.createElement("div"); now.innerHTML = await r.text();
          for (const a of [...poll.attributes]) now.setAttribute(a.name, a.value);
          update(poll, now);
          if (!poll.querySelector(".missing, .different")) return;
        }
      } catch {}
      setTimeout(look, ++tries < 60 ? 6000 : 30000);
    };
    look();
  }
})();
