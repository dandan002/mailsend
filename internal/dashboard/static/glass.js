// Glass bends what's behind its edge. Only Chromium can do that to a page, so elsewhere glass just blurs.
(() => {
  // Once something's passing under the title, it gets its glass.
  const under = () => document.documentElement.classList.toggle("under", scrollY > 4);
  addEventListener("scroll", under, { passive: true }); under();

  // A soft light follows the pointer round the rim.
  addEventListener("pointermove", (e) => {
    const g = e.target.closest?.(".glass, .panel, .top button, .top .button, .top .back"); if (!g) return;
    const r = g.getBoundingClientRect(); g.style.setProperty("--x", `${e.clientX - r.left}px`); g.style.setProperty("--y", `${e.clientY - r.top}px`);
  }, { passive: true });

  if (!navigator.userAgentData?.brands.some((b) => b.brand === "Chromium") || matchMedia("(prefers-reduced-transparency: reduce)").matches) return;
  const ns = "http://www.w3.org/2000/svg", svg = document.createElementNS(ns, "svg"), made = new Map();
  svg.setAttribute("width", 0); svg.setAttribute("height", 0); svg.setAttribute("aria-hidden", "true"); svg.style.position = "absolute"; document.body.append(svg);

  // Red and green say how far each pixel looks sideways and down: nothing in the middle, more towards the rim, as a rounded edge does.
  const lens = (w, h, radius) => {
    const id = `lens-${w}-${h}-${radius}`; if (made.has(id)) return id;
    const c = document.createElement("canvas"); c.width = w; c.height = h;
    const x = c.getContext("2d"), px = x.createImageData(w, h), r = Math.min(radius, w / 2, h / 2), rim = Math.min(16, h / 2.4);
    for (let j = 0; j < h; j++) for (let i = 0; i < w; i++) {
      const cx = Math.max(r - i - .5, i + .5 - (w - r), 0), cy = Math.max(r - j - .5, j + .5 - (h - r), 0);
      const sx = i + .5 < w / 2 ? -1 : 1, sy = j + .5 < h / 2 ? -1 : 1, corner = Math.hypot(cx, cy);
      let nx = 0, ny = 0, inside;
      if (cx && cy) { inside = r - corner; nx = sx * cx / corner; ny = sy * cy / corner; }
      else { const ex = Math.min(i + .5, w - i - .5), ey = Math.min(j + .5, h - j - .5); if (ex < ey) { inside = ex; nx = sx; } else { inside = ey; ny = sy; } }
      const t = Math.max(0, 1 - Math.max(0, inside) / rim), bend = 1 - Math.sqrt(1 - t * t), k = (j * w + i) * 4;
      px.data[k] = 128 - nx * bend * 127; px.data[k + 1] = 128 - ny * bend * 127; px.data[k + 2] = 128; px.data[k + 3] = 255;
    }
    x.putImageData(px, 0, 0);
    const f = document.createElementNS(ns, "filter"), set = (e, a) => { for (const [n, v] of Object.entries(a)) e.setAttribute(n, v); return e; };
    set(f, { id, x: 0, y: 0, width: w, height: h, filterUnits: "userSpaceOnUse", "color-interpolation-filters": "sRGB" });
    f.append(set(document.createElementNS(ns, "feImage"), { href: c.toDataURL(), x: 0, y: 0, width: w, height: h, result: "map" }),
      set(document.createElementNS(ns, "feDisplacementMap"), { in: "SourceGraphic", in2: "map", scale: 44, xChannelSelector: "R", yChannelSelector: "G" }));
    svg.append(f); made.set(id, f); return id;
  };
  const fit = (el) => {
    const w = Math.round(el.offsetWidth), h = Math.round(el.offsetHeight); if (!w || !h || w * h > 260000) return;
    el.style.setProperty("--lens", `blur(${h > 60 ? 10 : 3}px) url(#${lens(w, h, parseFloat(getComputedStyle(el).borderTopLeftRadius))})`);
  };
  const seen = new ResizeObserver((all) => { for (const e of all) fit(e.target); });
  // Only what the page passes under.
  const bar = document.querySelector(".side"), narrow = matchMedia("(max-width: 820px)");
  const watch = () => { if (narrow.matches) seen.observe(bar); else { seen.unobserve(bar); bar.style.removeProperty("--lens"); } };
  if (bar) { watch(); narrow.addEventListener("change", watch); }
  for (const el of document.querySelectorAll(".top button, .top .button, .top .back, .tip")) if (!el.matches(".primary")) seen.observe(el);
})();
