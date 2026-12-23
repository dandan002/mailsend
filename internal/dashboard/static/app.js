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

  // Asking first: what happens, and a button that says so.
  const sure = document.getElementById("sure");
  on("submit", "form[data-confirm]", (f, e) => {
    if (f.dataset.agreed) return delete f.dataset.agreed;
    e.preventDefault();
    const [title, ...rest] = f.dataset.confirm.split(/(?<=\?) /), yes = sure.querySelector(".danger");
    sure.querySelector("h2").textContent = title; sure.querySelector("p").textContent = rest.join(" "); yes.textContent = e.submitter.textContent.trim();
    sure.returnValue = "";
    sure.onclose = () => { if (sure.returnValue === "yes") { f.dataset.agreed = "1"; f.requestSubmit(e.submitter); } };
    sure.showModal();
  });
  on("submit", "form", (f, e) => {
    const b = e.submitter;
    if (e.defaultPrevented || f.getAttribute("method") !== "post") return;
    // Pressing twice shouldn't do it twice.
    if (f.dataset.sent) return e.preventDefault();
    f.dataset.sent = "1";
    if (b?.dataset.busy) setTimeout(() => { b.textContent = b.dataset.busy; b.disabled = true; });
  });
  addEventListener("pageshow", () => { for (const f of document.querySelectorAll("form[data-sent]")) delete f.dataset.sent; });
  on("change", "#tls", (s) => { const p = document.getElementById("port"), usual = { starttls: "587", tls: "465", none: "25" }; if (Object.values(usual).includes(p.value) || !p.value) p.value = usual[s.value]; });
  on("change", "form[data-auto] select", (s) => s.form.requestSubmit());

  // A whole row is a link, without getting in the way of selecting text or the links in it.
  on("click", "tr[data-href]", (tr, e) => { if (!e.target.closest("a, button") && !String(getSelection())) (e.metaKey || e.ctrlKey ? open(tr.dataset.href) : (location.href = tr.dataset.href)); });

  on("input", "[data-preview]", (i) => { for (const b of document.querySelectorAll("[data-domain]")) b.textContent = i.value.trim().toLowerCase().replace(/^https?:\/\//, "").split("/")[0] || i.placeholder; });

  for (const box of document.querySelectorAll("[data-tabs]")) {
    const show = (name) => {
      for (const t of box.querySelectorAll("[data-tab]")) { t.setAttribute("aria-selected", t.dataset.tab === name); t.tabIndex = t.dataset.tab === name ? 0 : -1; if (t.dataset.tab === name) t.prepend(box.querySelector(".thumb")); }
      for (const p of box.querySelectorAll("[data-panel]")) p.hidden = p.dataset.panel !== name;
    };
    const slide = (name) => {
      if (box.querySelector(`[data-tab="${name}"]`).ariaSelected === "true") return;
      if (!document.startViewTransition) return show(name);
      try { document.startViewTransition({ update: () => show(name), types: ["same"] }); } catch { show(name); }
    };
    show(box.querySelector("[data-tab]").dataset.tab);
    box.addEventListener("click", (e) => { const t = e.target.closest("[data-tab]"); if (t) slide(t.dataset.tab); });
    box.addEventListener("keydown", (e) => {
      const tabs = [...box.querySelectorAll("[data-tab]")], at = tabs.indexOf(e.target);
      if (at < 0 || !["ArrowLeft", "ArrowRight"].includes(e.key)) return;
      const next = tabs[(at + (e.key === "ArrowRight" ? 1 : tabs.length - 1)) % tabs.length]; slide(next.dataset.tab); next.focus();
    });
  }

  // Changes only what's different, so nobody loses their place or what they'd selected.
  const update = (was, now) => {
    if (was.isEqualNode(now)) return;
    const a = [...was.childNodes], b = [...now.childNodes];
    if (was.nodeType !== 1 || was.nodeName !== now.nodeName || a.length !== b.length) return was.replaceWith(now);
    for (const x of [...was.attributes]) if (!now.hasAttribute(x.name)) was.removeAttribute(x.name);
    for (const x of now.attributes) if (was.getAttribute(x.name) !== x.value) was.setAttribute(x.name, x.value);
    a.forEach((n, i) => update(n, b[i]));
  };
  let moved = 0; addEventListener("pointermove", () => { moved = Date.now(); }, { passive: true });
  // Rows are told apart by what they're about: new ones land, and the rest stay where they are.
  const key = (r) => r.dataset.key || r.dataset.href;
  const rows = (was, now) => {
    const had = new Map([...was.rows].map((r) => [key(r), r])), coming = [...now.rows];
    // Nothing moves under someone who's about to click.
    if (was.matches(":hover") && Date.now() - moved < 2000 && coming.some((r) => !had.has(key(r)))) return;
    const still = matchMedia("(prefers-reduced-motion: reduce)").matches, top = new Map([...was.rows].map((r) => [r, r.offsetTop]));
    let at = was.firstElementChild;
    for (const r of coming) {
      const old = had.get(key(r));
      if (old) { had.delete(key(r)); if (old === at) at = at.nextElementSibling; else was.insertBefore(old, at); update(old, r); }
      else { r.classList.add("new"); was.insertBefore(r, at); }
    }
    for (const r of had.values()) r.remove();
    // The others make room.
    if (!still) for (const [r, y] of top) if (r.isConnected && r.offsetTop !== y) r.animate([{ transform: `translateY(${y - r.offsetTop}px)` }, { transform: "none" }], { duration: 320, easing: "cubic-bezier(.22, 1, .36, 1)" });
  };

  // Pages keep themselves up to date while someone's looking: quickly when something's on its way, and slower as time goes by.
  const visible = () => document.hidden ? new Promise((r) => document.addEventListener("visibilitychange", r, { once: true })) : null;
  const page = async (url) => { const r = await fetch(url); if (r.redirected || !r.ok) throw r; return new DOMParser().parseFromString(await r.text(), "text/html"); };
  if (document.querySelector("[data-live]")) {
    const started = Date.now();
    const look = async () => {
      await visible();
      try {
        const now = await page(location.href);
        for (const el of document.querySelectorAll("[data-live]")) {
          const next = now.querySelector(`[data-live="${el.dataset.live}"]`);
          if (!next || next.nodeName !== el.nodeName) return location.replace(location.href.split("#")[0]);
          if (el.nodeName === "TBODY") rows(el, next); else update(el, next);
        }
      } catch (e) { if (e instanceof Response && e.redirected) return location.replace(location.href.split("#")[0]); }
      again();
    };
    const again = () => setTimeout(look, document.querySelector("[data-wait]") && Date.now() - started < 60000 ? 1500 : Date.now() - started < 600000 ? 6000 : 30000);
    again();
  }

  // An invite's page waits for whoever uses it, and says who came.
  const join = document.querySelector("[data-join]");
  if (join) {
    const agents = async () => [...(await page("/dashboard/agents")).querySelectorAll('tr[data-href^="/dashboard/agents/"] td a')];
    let known;
    const look = async () => {
      await visible();
      try {
        const all = await agents();
        const came = known && all.find((a) => !known.has(a.getAttribute("href")));
        known ??= new Set(all.map((a) => a.getAttribute("href")));
        if (came) {
          const a = document.createElement("a"); a.href = came.getAttribute("href"); a.textContent = came.textContent;
          const s = document.createElement("span"); s.className = "good"; s.textContent = " joined";
          join.replaceChildren(a, s); document.querySelector(".prompt").classList.add("joined");
          return;
        }
      } catch {}
      setTimeout(look, 2500);
    };
    look();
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
