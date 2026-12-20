(function () {
  "use strict";

  var REPO = "Waddah0-0/gemini-pc-mcp";
  var CACHE_KEY = "gemini-pc-mcp-gh-cache-v2";
  var CACHE_TTL_MS = 10 * 60 * 1000;
  var THEME_KEY = "gemini-pc-mcp-theme";

  var FALLBACK_TAG = "v0.2.3";
  var FALLBACK_WIN_AMD64 = "https://github.com/" + REPO + "/releases/download/v0.2.3/gemini-pc-mcp_0.2.3_windows_amd64.zip";
  var FALLBACK_WIN_ARM64 = "https://github.com/" + REPO + "/releases/download/v0.2.3/gemini-pc-mcp_0.2.3_windows_arm64.zip";

  const clone = "git clone https://github.com/" + REPO + ".git\ncd gemini-pc-mcp\n";
  function stdioConfig(command) {
    return JSON.stringify({
      mcpServers: {"pc-control": {command, args: ["start", "--transport", "stdio"]}}
    }, null, 2);
  }
  const COMMANDS = {
    windows: {
      tailscale: ".\\gemini-pc-mcp.exe start --tunnel tailscale --tray",
      build: clone + 'go build -ldflags="-s -w" -o bin\\gemini-pc-mcp.exe .\\cmd\\gemini-pc-mcp',
      stdio: stdioConfig("C:\\path\\to\\gemini-pc-mcp.exe")
    },
    linux: {
      tailscale: "./gemini-pc-mcp doctor\n./gemini-pc-mcp start --tunnel tailscale",
      build: clone + 'CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/gemini-pc-mcp ./cmd/gemini-pc-mcp',
      stdio: stdioConfig("/home/your-user/gemini-pc-mcp/bin/gemini-pc-mcp")
    }
  };

  /* ---------- Theme toggle ---------- */
  function updateThemeLabels(theme) {
    var next = theme === "dark" ? "Light" : "Dark";
    document.querySelector("[data-theme-toggle]").setAttribute("aria-label", "Switch to " + next + " mode");
  }

  function setTheme(theme) {
    document.documentElement.setAttribute("data-theme", theme);
    try {
      localStorage.setItem(THEME_KEY, theme);
    } catch (e) {}
    updateThemeLabels(theme);
  }

  var initialTheme = document.documentElement.getAttribute("data-theme") || "dark";
  updateThemeLabels(initialTheme);

  document.querySelectorAll("[data-theme-toggle]").forEach(function (btn) {
    btn.addEventListener("click", function () {
      var cur = document.documentElement.getAttribute("data-theme") || "dark";
      setTheme(cur === "dark" ? "light" : "dark");
    });
  });

  /* ---------- Sticky navigation ---------- */
  const header = document.querySelector("header");
  function updateHeader() {
    header.classList.toggle("raised", window.scrollY > 8);
  }
  updateHeader();
  window.addEventListener("scroll", updateHeader, {passive: true});

  var menuBtn = document.querySelector("[data-menu-toggle]");
  var mobileMenu = document.querySelector("#menu");
  function showMenu(open) {
    mobileMenu.classList.toggle("is-open", open);
    menuBtn.setAttribute("aria-expanded", String(open));
    menuBtn.textContent = open ? "Close" : "Menu";
  }
  menuBtn.addEventListener("click", function () {
    showMenu(!mobileMenu.classList.contains("is-open"));
    if (mobileMenu.classList.contains("is-open")) mobileMenu.querySelector("a").focus();
  });
  document.addEventListener("focusin", function (event) {
    if (mobileMenu.classList.contains("is-open") && !header.contains(event.target)) showMenu(false);
  });
  window.matchMedia("(max-width: 1000px)").addEventListener("change", () => showMenu(false));
  document.addEventListener("click", function (event) {
    if (!menuBtn.contains(event.target)) showMenu(false);
  });
  document.addEventListener("keydown", function (event) {
    if (event.key === "Escape" && mobileMenu.classList.contains("is-open")) {
      showMenu(false);
      menuBtn.focus();
    }
  });

  /* ---------- Platform-specific setup and copy ---------- */
  let os = "windows";
  let activeCmdKey = "tailscale";
  let linuxAvailable = false;

  function defaultSetup(platform) {
    return platform === "linux" && !linuxAvailable ? "build" : "tailscale";
  }
  const cmdDisplay = document.querySelector("[data-cmd-display]");
  const cmdCopy = document.querySelector("[data-cmd-copy]");
  let copyTimer;

  function showSetup(platform, key) {
    os = platform;
    activeCmdKey = key;
    document.querySelectorAll("[data-os]").forEach(button =>
      button.setAttribute("aria-pressed", String(button.dataset.os === os)));
    document.querySelectorAll("[data-host]").forEach(el => {
      el.hidden = el.dataset.host !== os;
    });
    document.querySelectorAll("[data-help]").forEach(el => {
      el.hidden = el.dataset.help !== key;
    });
    document.querySelectorAll("[data-cmd-tab]").forEach(button =>
      button.setAttribute("aria-pressed", String(button.dataset.cmdTab === key)));
    cmdDisplay.textContent = COMMANDS[os][key];
    clearTimeout(copyTimer);
    cmdCopy.textContent = "Copy";
    cmdCopy.classList.remove("is-copied");
  }

  document.querySelectorAll("[data-os]").forEach(button => {
    button.addEventListener("click", () => {
      if (button.dataset.os !== os) {
        showSetup(button.dataset.os, defaultSetup(button.dataset.os));
      }
    });
  });
  document.querySelectorAll("[data-cmd-tab]").forEach(button => {
    button.addEventListener("click", () => showSetup(os, button.dataset.cmdTab));
  });
  document.querySelectorAll("[data-linux-setup]").forEach(link => {
    link.addEventListener("click", () => showSetup("linux", defaultSetup("linux")));
  });
  document.querySelector(".client-note").addEventListener("click", () => {
    document.querySelector("#clients details").open = true;
  });
  document.querySelector('[data-host="linux"] a[href="#platforms"]').addEventListener("click", () => {
    document.querySelector("#requirements").open = true;
  });
  showSetup(os, activeCmdKey);

  if (cmdCopy) {
    cmdCopy.addEventListener("click", function () {
      var text = COMMANDS[os][activeCmdKey];
      var finish = function (ok) {
        if (text !== COMMANDS[os][activeCmdKey]) return;
        cmdCopy.textContent = ok === false ? "Select text to copy" : "Copied";
        cmdCopy.classList.add("is-copied");
        if (copyTimer) clearTimeout(copyTimer);
        copyTimer = setTimeout(function () {
          cmdCopy.textContent = "Copy";
          cmdCopy.classList.remove("is-copied");
        }, 1800);
      };
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(finish).catch(function () {
          finish(fallbackCopy(text));
        });
      } else {
        finish(fallbackCopy(text));
      }
    });
  }

  function fallbackCopy(text) {
    var ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    var success = false;
    try { success = document.execCommand("copy"); } catch (e) {}
    document.body.removeChild(ta);
    cmdCopy.focus();
    return success;
  }

  /* The three recordings retain their own playback position. */
  const carousel = document.querySelector("#demos");
  const films = Array.from(carousel.querySelectorAll(".film"));
  const dots = carousel.querySelectorAll(".dots button");
  const reel = carousel.querySelector(".reel");
  let current = 0;

  function labelCover(film, active) {
    const cover = film.querySelector(".cover");
    const action = film.querySelector("video").currentTime > 0 ? "Resume" : "Play";
    cover.title = (active ? action : "Select") + " " + film.dataset.title;
    cover.setAttribute("aria-label", cover.title);
  }

  function selectFilm(index) {
    current = (index + films.length) % films.length;
    films.forEach((film, i) => {
      const video = film.querySelector("video");
      const cover = film.querySelector(".cover");
      const position = (i - current + films.length + 1) % films.length - 1;
      const active = position === 0;
      if (!active) {
        video.pause();
        video.controls = false;
        cover.hidden = false;
      }
      // The outer preview crosses behind the center when the reel wraps.
      film.classList.toggle("wrapping", Math.abs(position - Number(film.dataset.position)) === 2);
      film.dataset.position = position;
      video.inert = !active;
      labelCover(film, active);
      dots[i].title = film.dataset.title;
      dots[i].setAttribute("aria-pressed", String(active));
    });
    const film = films[current];
    carousel.querySelector("h2").textContent = film.dataset.title;
    carousel.querySelector("p").textContent = film.dataset.caption;
    carousel.querySelector("[data-video-direct]").href = film.querySelector("video").src;
  }

  films.forEach((film, i) => {
    const video = film.querySelector("video");
    const cover = film.querySelector(".cover");
    video.controls = false;
    cover.hidden = false;
    video.addEventListener("ended", () => {
      const focused = document.activeElement === video;
      // Reset the media element to its poster state. Seeking to zero alone
      // would show the first decoded frame instead of the chosen still.
      video.controls = false;
      video.load();
      cover.hidden = false;
      labelCover(film, current === i);
      if (focused && current === i) cover.focus({preventScroll: true});
    });
    cover.addEventListener("click", () => {
      if (current !== i) {
        selectFilm(i);
        return;
      }
      const bounds = reel.getBoundingClientRect();
      if (bounds.bottom > window.innerHeight || bounds.top < header.offsetHeight) {
        reel.scrollIntoView({block: "center"});
      }
      cover.hidden = true;
      video.controls = true;
      video.focus({preventScroll: true});
      video.play().catch(() => {
        // Leave native controls available if the browser blocks playback.
      });
    });
    dots[i].addEventListener("click", () => selectFilm(i));
  });
  carousel.querySelectorAll("[data-step]").forEach(button => {
    button.addEventListener("click", () => selectFilm(current + Number(button.dataset.step)));
  });
  carousel.addEventListener("keydown", event => {
    if (event.target.matches("video") || event.altKey || event.ctrlKey || event.metaKey) return;
    const direction = {ArrowLeft: -1, ArrowRight: 1}[event.key];
    if (!direction) return;
    event.preventDefault();
    selectFilm(current + direction);
    if (event.target.closest(".film")) films[current].querySelector(".cover").focus({preventScroll: true});
    if (event.target.closest(".dots")) dots[current].focus({preventScroll: true});
  });

  let start;
  reel.addEventListener("touchstart", event => {
    start = event.touches.length === 1 && !event.target.matches("video") ? event.touches[0] : null;
  }, {passive: true});
  reel.addEventListener("touchend", event => {
    if (!start) return;
    const end = event.changedTouches[0];
    const delta = end.clientX - start.clientX;
    if (Math.abs(delta) > Math.max(36, Math.abs(end.clientY - start.clientY) * 1.4)) {
      if (event.cancelable) event.preventDefault();
      selectFilm(current - Math.sign(delta));
    }
    start = null;
  }, {passive: false});
  selectFilm(0);

  const chapters = document.querySelectorAll(".chapters button");
  const frames = document.querySelectorAll(".frames img");
  const viewer = document.querySelector(".viewer");
  const enlarged = viewer.querySelector("img");
  const frameTitle = viewer.querySelector("#frame-title");
  const viewport = viewer.querySelector(".viewport");
  const magnify = viewer.querySelector(".magnify");
  magnify.addEventListener("click", event => {
    const zoom = magnify.getAttribute("aria-pressed") === "false";
    const rect = magnify.getBoundingClientRect();
    const x = event.detail ? event.clientX - rect.left : rect.width / 2;
    const y = event.detail ? event.clientY - rect.top : rect.height / 2;
    magnify.setAttribute("aria-pressed", String(zoom));
    if (zoom) {
      viewport.scrollLeft = 2 * x - viewport.clientWidth / 2;
      viewport.scrollTop = 2 * y - viewport.clientHeight / 2;
    }
  });
  let chapter = Array.from(chapters).findIndex(button => button.getAttribute("aria-pressed") === "true");

  function showChapter(index) {
    chapter = (index + chapters.length) % chapters.length;
    chapters.forEach((button, i) => {
      button.setAttribute("aria-pressed", String(i === chapter));
      frames[i].setAttribute("aria-hidden", String(i !== chapter));
    });
    magnify.setAttribute("aria-pressed", "false");
    viewport.scrollTo(0, 0);
    enlarged.src = frames[chapter].src;
    enlarged.alt = frames[chapter].alt;
    frameTitle.textContent = chapters[chapter].textContent.trim();
  }
  chapters.forEach((button, index) => button.addEventListener("click", () => showChapter(index)));
  document.querySelector(".expand").addEventListener("click", () => {
    showChapter(chapter);
    viewer.showModal();
  });
  viewer.querySelectorAll("[data-frame]").forEach(button => {
    button.addEventListener("click", () => showChapter(chapter + Number(button.dataset.frame)));
  });
  viewer.querySelector(".dismiss").addEventListener("click", () => viewer.close());
  viewer.addEventListener("keydown", event => {
    if (event.altKey || event.ctrlKey || event.metaKey) return;
    if (magnify.getAttribute("aria-pressed") === "true") return;
    if (event.key === "ArrowLeft") showChapter(chapter - 1);
    if (event.key === "ArrowRight") showChapter(chapter + 1);
  });

  /* ---------- Tool category filter ---------- */
  var toolItems = Array.prototype.slice.call(document.querySelectorAll("#tools-grid .tool-item"));
  document.querySelectorAll("[data-tool-filter]").forEach(function (tab) {
    tab.addEventListener("click", function () {
      var cat = tab.getAttribute("data-tool-filter");
      document.querySelectorAll("[data-tool-filter]").forEach(function (t) {
        t.setAttribute("aria-pressed", String(t === tab));
      });
      document.getElementById("tools-grid").scrollTop = 0;
      toolItems.forEach(function (item) {
        var match = cat === "all" || item.getAttribute("data-cat") === cat;
        item.classList.toggle("is-hidden", !match);
      });
    });
  });

  /* ---------- Live GitHub metadata ---------- */
  function validStars(stars) {
    return Number.isSafeInteger(stars) && stars >= 0;
  }

  function showStars(stars) {
    if (!validStars(stars)) return;
    const count = document.querySelector("[data-star-count]");
    count.textContent = "★ " + stars;
    count.parentElement.setAttribute("aria-label", "GitHub, " + stars + (stars === 1 ? " star" : " stars"));
  }

  // Early releases shipped Linux archives with stub desktop tools. Check
  // ancestry instead of assuming every larger version contains the X11 PR.
  const X11_COMMIT = "1949878377d00f661d3d8cce6fe438c150611a02";

  function showLinuxDownloads(data) {
    linuxAvailable = Boolean(data.linuxAmd64 || data.linuxArm64);
    for (const [arch, url] of [["amd64", data.linuxAmd64], ["arm64", data.linuxArm64]]) {
      document.querySelectorAll("[data-download-linux-" + arch + "]").forEach(link => {
        link.hidden = !url;
        if (url) link.href = url;
        else link.removeAttribute("href");
      });
    }
    document.querySelectorAll("[data-linux-source]").forEach(el => {
      el.hidden = linuxAvailable;
    });
    document.querySelector("[data-linux-binary]").hidden = !linuxAvailable;
  }

  function showRelease(data) {
    showLinuxDownloads(data);
    document.querySelector("[data-version-label]").textContent = data.tag || FALLBACK_TAG;
    document.querySelectorAll("[data-download-win-amd64]").forEach(el => {
      el.href = data.winAmd64 || FALLBACK_WIN_AMD64;
    });
    document.querySelectorAll("[data-download-win-arm64]").forEach(el => {
      el.href = data.winArm64 || FALLBACK_WIN_ARM64;
    });
  }

  async function readRelease(release, signal, previous) {
    if (!release?.tag_name || !Array.isArray(release.assets)) return null;
    const data = {tag: release.tag_name};
    const linux = {};
    for (const asset of release.assets) {
      if (!asset?.name || !asset.browser_download_url || (asset.state && asset.state !== "uploaded")) continue;
      if (asset.name.endsWith("_linux_amd64.tar.gz")) linux.linuxAmd64 = asset.browser_download_url;
      if (asset.name.endsWith("_linux_arm64.tar.gz")) linux.linuxArm64 = asset.browser_download_url;
      if (asset.name.endsWith("windows_amd64.zip")) data.winAmd64 = asset.browser_download_url;
      if (asset.name.endsWith("windows_arm64.zip")) data.winArm64 = asset.browser_download_url;
    }
    if (data.tag === "v0.2.3" || !(linux.linuxAmd64 || linux.linuxArm64)) return data;

    // Don't hold up the Windows links while GitHub verifies the Linux tag.
    if (previous?.tag !== data.tag) showRelease(data);
    const comparison = await fetch("https://api.github.com/repos/" + REPO +
      "/compare/" + X11_COMMIT + "..." + encodeURIComponent(data.tag) + "?per_page=1", {signal});
    if (!comparison.ok) return null;
    const {status} = await comparison.json();
    if (status === "ahead" || status === "identical") Object.assign(data, linux);
    return data;
  }

  // Each endpoint refreshes independently. Leave the last successful value
  // visible during refresh and keep the static links on a first offline visit.
  async function loadMetadata(name, path, parse, render) {
    const key = CACHE_KEY + "-" + name;
    let cached;
    try {
      cached = JSON.parse(localStorage.getItem(key));
      if (!cached) {
        // Reuse existing visitors' combined cache until the first refresh.
        const legacy = JSON.parse(localStorage.getItem(CACHE_KEY));
        if (legacy?.data) {
          cached = {ts: legacy.ts, data: name === "stars" ? legacy.data.stars : legacy.data};
        }
      }
    } catch {
      // Storage may be unavailable or contain invalid JSON.
    }

    if (name === "stars" ? validStars(cached?.data) : cached?.data?.tag) {
      render(cached.data);
      const age = Date.now() - cached.ts;
      if (age >= 0 && age < CACHE_TTL_MS) return;
    }

    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 6000);
    try {
      const response = await fetch("https://api.github.com/repos/" + REPO + path, {
        signal: controller.signal
      });
      if (!response.ok) return;
      const data = await parse(await response.json(), controller.signal, cached?.data);
      if (data == null) return;
      render(data);
      localStorage.setItem(key, JSON.stringify({ts: Date.now(), data}));
    } catch {
      // Network failures and blocked storage never erase a displayed value.
    } finally {
      clearTimeout(timeout);
    }
  }

  loadMetadata("stars", "", repo => {
    return validStars(repo?.stargazers_count) ? repo.stargazers_count : null;
  }, showStars);
  loadMetadata("release", "/releases/latest", readRelease, showRelease);
})();
