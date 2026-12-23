(() => {
  const html = document.documentElement;
  const themeBtn = document.getElementById("themeToggle");
  const themeIcon = document.getElementById("themeIcon");
  const langBtn = document.getElementById("langToggle");
  const langLabel = document.getElementById("langLabel");

  const previewViews = {
    comfy: {
      src: "./screenshots/comfy-dashboard.png?v=3",
      wide: true,
      zh: "独立舒适窗口：原生 macOS 红绿灯、Liquid Glass 材质与全模型用量排行。",
      en: "Standalone desktop window with native traffic lights, Liquid Glass vibrancy & model breakdown.",
    },
    heat: {
      src: "./screenshots/compact-heat.png?v=2",
      wide: false,
      zh: "菜单栏紧凑卡片 · 活跃热力图（支持日历 / 星期 × 时段与悬浮详情）。",
      en: "Compact menu bar card — Activity Heatmap (calendar / weekday × hour with hover details).",
    },
    trend: {
      src: "./screenshots/compact-trend.png?v=2",
      wide: false,
      zh: "菜单栏紧凑卡片 · 每日趋势（入/出/缓堆叠柱状图与平滑曲线切换）。",
      en: "Compact menu bar card — Daily Trend (stacked bars & smooth area curve).",
    },
    search: {
      src: "./screenshots/compact-search.png?v=2",
      wide: false,
      zh: "⌘K 会话全文检索 · 本地 SQLite FTS5 + BM25，一键复制 CLI 恢复命令。",
      en: "⌘K Full-Text Search — Local SQLite FTS5 + BM25 with one-click CLI resume copy.",
    },
  };

  let activePreview = "comfy";
  let activeHeroTab = "heat";

  function applyTheme(theme) {
    html.dataset.theme = theme;
    const tc = document.getElementById("themeColor");
    if (tc) tc.content = theme === "dark" ? "#0d1118" : "#f5f9ff";
    if (themeIcon) {
      themeIcon.innerHTML = `<use href="#ico-${theme === "dark" ? "sun" : "moon"}"/>`;
    }
    try { localStorage.setItem("tokbar-theme", theme); } catch {}
  }

  function renderPreview(key) {
    const view = previewViews[key];
    if (!view) return;
    activePreview = key;
    const lang = html.dataset.lang || "zh";
    const img = document.getElementById("shotImg");
    const frame = document.getElementById("shotFrame");
    const cap = document.getElementById("shotCaption");

    if (img) img.src = view.src;
    if (frame) {
      frame.classList.toggle("wide", view.wide);
      frame.classList.toggle("compact", !view.wide);
    }
    if (cap) cap.textContent = view[lang] || view.zh;

    document.querySelectorAll("[data-preview-tab]").forEach((btn) => {
      const on = btn.dataset.previewTab === key;
      btn.classList.toggle("active", on);
      btn.setAttribute("aria-selected", String(on));
    });
  }

  function renderHeroTab(key) {
    const view = previewViews[key];
    if (!view) return;
    activeHeroTab = key;
    const lang = html.dataset.lang || "zh";
    const heroImg = document.getElementById("heroShotImg");
    const heroHint = document.getElementById("heroShotHint");
    if (heroImg) heroImg.src = view.src;
    if (heroHint) heroHint.textContent = view[lang] || view.zh;

    document.querySelectorAll("[data-pop-tab]").forEach((btn) => {
      const on = btn.dataset.popTab === key;
      btn.classList.toggle("active", on);
      btn.setAttribute("aria-selected", String(on));
    });
  }

  function applyLang(lang) {
    html.dataset.lang = lang;
    html.lang = lang === "zh" ? "zh-CN" : "en";
    if (langLabel) langLabel.textContent = lang === "zh" ? "EN" : "中文";
    document.querySelectorAll("[data-zh][data-en]").forEach((el) => {
      el.textContent = el.dataset[lang] || el.textContent;
    });
    document.title = lang === "zh"
      ? "TokBar — 开源 macOS AI Coding Token 统计与 ⌘K 会话检索工具"
      : "TokBar — Open-Source macOS AI Coding Token Monitor & ⌘K Search";
    renderPreview(activePreview);
    renderHeroTab(activeHeroTab);
    try { localStorage.setItem("tokbar-lang", lang); } catch {}
  }

  applyTheme(html.dataset.theme || "light");
  applyLang(html.dataset.lang || "zh");

  themeBtn?.addEventListener("click", () => {
    applyTheme(html.dataset.theme === "dark" ? "light" : "dark");
  });
  langBtn?.addEventListener("click", () => {
    applyLang(html.dataset.lang === "zh" ? "en" : "zh");
  });

  document.querySelectorAll("[data-pop-tab]").forEach((btn) => {
    btn.addEventListener("click", () => renderHeroTab(btn.dataset.popTab));
  });

  document.querySelectorAll("[data-preview-tab]").forEach((btn) => {
    btn.addEventListener("click", () => renderPreview(btn.dataset.previewTab));
  });

  // Quick install command switcher + copy
  const installCmds = {
    brew: "brew install --cask charlzyx/tap/tokbar",
    upgrade: "brew upgrade --cask tokbar",
  };
  let activeInstall = "brew";
  const installCmdEl = document.getElementById("installCmd");
  const installModeBtns = document.querySelectorAll("[data-install-mode]");
  const copyInstallBtn = document.getElementById("copyInstallBtn");

  installModeBtns.forEach((btn) => {
    btn.addEventListener("click", () => {
      activeInstall = btn.dataset.installMode || "brew";
      if (installCmdEl) installCmdEl.textContent = installCmds[activeInstall];
      installModeBtns.forEach((b) => {
        const on = b.dataset.installMode === activeInstall;
        b.classList.toggle("active", on);
        b.setAttribute("aria-selected", String(on));
      });
    });
  });

  function copyWithFeedback(btn, text) {
    if (navigator.clipboard && text) {
      navigator.clipboard.writeText(text).catch(() => {});
    }
    const label = btn?.querySelector("span");
    if (!label) return;
    const prev = label.textContent;
    label.textContent = (html.dataset.lang || "zh") === "zh" ? "已复制" : "Copied";
    setTimeout(() => { label.textContent = prev; }, 1600);
  }

  copyInstallBtn?.addEventListener("click", () => {
    copyWithFeedback(copyInstallBtn, installCmds[activeInstall] || "");
  });

  const cardBrewCopyBtn = document.getElementById("cardBrewCopyBtn");
  cardBrewCopyBtn?.addEventListener("click", () => {
    copyWithFeedback(cardBrewCopyBtn, installCmds.brew);
  });

  function fmtBytes(n) {
    if (!Number.isFinite(n) || n <= 0) return "";
    return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  }

  fetch("/api/update.json")
    .then((r) => (r.ok ? r.json() : null))
    .then((data) => {
      if (!data) return;
      document.querySelectorAll("[data-version]").forEach((el) => {
        el.textContent = data.tag || `v${data.version}`;
      });
      const dmgSize = document.getElementById("dmgSize");
      if (dmgSize && data.dmgSizeBytes) {
        dmgSize.textContent = fmtBytes(data.dmgSizeBytes);
      }
      const shaBox = document.getElementById("dmgShaBox");
      if (shaBox && data.dmgSha256) {
        shaBox.textContent = `SHA-256: ${data.dmgSha256}`;
        shaBox.hidden = false;
      }
    })
    .catch(() => {});
})();
