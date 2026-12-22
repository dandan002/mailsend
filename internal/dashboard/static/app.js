// The dashboard works without this; it makes it nicer.
(() => {
  const on = (type, selector, fn) => document.addEventListener(type, (e) => { const el = e.target.closest?.(selector); if (el) fn(el, e); });

  // Times are shown in the reader's zone from the next page on.
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  if (zone && !document.cookie.includes(`tz=${encodeURIComponent(zone)}`)) document.cookie = `tz=${encodeURIComponent(zone)}; path=/dashboard; max-age=31536000; samesite=lax`;

  // On a phone the menu scrolls sideways; start with where we are in view.
  const here = document.querySelector("nav [aria-current=page]"), menu = here?.parentElement;
  if (menu && menu.scrollWidth > menu.clientWidth) menu.scrollLeft = here.offsetLeft - menu.clientWidth / 2 + here.offsetWidth / 2;

  // A note is said once: not again when the page is reloaded.
  if (location.search.includes("ok=")) { const u = new URL(location); u.searchParams.delete("ok"); history.replaceState(null, "", u); }
  // So is a secret. Reloading would make another.
  const once = document.querySelector("[data-shown]");
  if (once) history.replaceState(null, "", once.dataset.shown);

  on("click", "[data-copy]", async (b) => {
    try { await navigator.clipboard.writeText(b.dataset.copy); } catch {
      // Without https there's no clipboard to write to, so the old way.
      const t = document.createElement("textarea"); t.value = b.dataset.copy; t.className = "sr"; (b.closest("dialog") || document.body).append(t); t.select(); document.execCommand("copy"); t.remove();
    }
    b.classList.add("copied"); setTimeout(() => b.classList.remove("copied"), 1600);
  });

  on("click", "[data-open]", (b) => document.getElementById(b.dataset.open)?.showModal());
  on("click", "[data-close]", (b) => b.closest("dialog").close());
  on("click", "dialog", (d, e) => { if (e.target === d) d.close(); });
  for (const d of document.querySelectorAll("dialog[open]")) { d.close(); d.showModal(); }

  on("submit", "form[data-confirm]", (f, e) => { if (!confirm(f.dataset.confirm)) e.preventDefault(); });
  on("submit", "form", (f, e) => {
    const b = e.submitter;
    if (!e.defaultPrevented && b?.dataset.busy) setTimeout(() => { b.textContent = b.dataset.busy; b.disabled = true; });
  });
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
          const html = await r.text();
          // Not while someone's selecting from it.
          if (!poll.contains(getSelection().anchorNode) || getSelection().isCollapsed) poll.innerHTML = html;
          if (!poll.querySelector(".missing")) return;
        }
      } catch {}
      setTimeout(look, ++tries < 60 ? 6000 : 30000);
    };
    look();
  }
})();
