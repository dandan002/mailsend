// Going from a list to one of its things and back, the row and the title are the same thing, so one becomes the other.
// Browsers that can't do this between pages just open the page. This runs before the page is drawn, so it's on its own.
(() => {
  // The chart draws itself once a visit, not every time it's passed.
  try { if (location.pathname === "/dashboard" && !sessionStorage.seen) { sessionStorage.seen = 1; document.documentElement.classList.add("first"); } } catch {}

  const still = matchMedia("(prefers-reduced-motion: reduce)");
  const path = (url) => { try { return new URL(url).pathname; } catch { return ""; } };
  const row = (to) => [...document.querySelectorAll("tr[data-href]")].find((r) => r.dataset.href === to)?.querySelector("td a");
  const name = (other, transition) => {
    const it = row(other) || (other && other === document.querySelector(".back")?.getAttribute("href") ? document.querySelector("h1") : null);
    if (!it) return;
    it.style.viewTransitionName = "title";
    transition.finished.finally(() => { it.style.viewTransitionName = ""; });
  };
  const go = (other, transition) => { if (other === location.pathname) transition.types?.add("same"); else if (!still.matches) name(other, transition); };
  addEventListener("pageswap", (e) => { if (e.viewTransition) go(path(e.activation?.entry?.url), e.viewTransition); });
  addEventListener("pagereveal", (e) => { if (e.viewTransition) go(path(self.navigation?.activation?.from?.url), e.viewTransition); });
})();
