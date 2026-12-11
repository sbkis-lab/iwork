// One event stream for the whole panel: pages are swapped in place, so this
// script, its event source and the assistant drawer live as long as the tab.
// Every write on the server arrives as a 'change'; the page re-fetches its own
// main section (see layout.html), so what is shown is always rendered by the
// server, never patched here.
(function () {
  if (window.iworkPanel) return;
  window.iworkPanel = true;
  var live = document.getElementById("live");
  var source;
  // The text of code review drafts the server does not have yet, by box.
  var unsaved = {};

  function here() {
    var m = document.getElementById("main");
    return m ? m.dataset : {};
  }

  function connect() {
    if (source) return;
    source = new EventSource("/api/events");
    source.onopen = function () {
      checkNotices();
      live.textContent = "live";
      live.classList.add("on");
    };
    source.onerror = function () {
      live.textContent = "reconnecting";
      live.classList.remove("on");
    };
    // A change refreshes the page only when it can be about what the page
    // shows: its project's, its task's, or one of neither. Tool runs move only
    // the tool chips.
    source.addEventListener("change", function (e) {
      var ev = {};
      try { ev = JSON.parse(e.data); } catch (_) {}
      if (ev.kind === "tool") {
        htmx.trigger(document.body, "iwork:tool");
        if (location.pathname === "/tools") htmx.trigger(document.body, "iwork:changed");
        return;
      }
      if (ev.kind === "notice") return checkNotices();
      // A code review is read line by line, so only its own news (and its PRs')
      // redraws it; nobody else needs to hear an agent turn a page.
      var reading = document.getElementById("cr");
      if (ev.kind === "codereview-live") {
        if (reading) htmx.trigger(document.body, "iwork:reviewlive");
        return;
      }
      if (reading && ev.kind !== "codereview" && ev.kind !== "pr") {
        htmx.trigger(document.body, "iwork:any");
        return;
      }
      if (reading) htmx.trigger(document.body, "iwork:reviewlive");
      var h = here();
      var task = (h.here || "").indexOf("/t/") === 0 ? h.here.slice(3) : "";
      if ((!h.project || !ev.project || ev.project === h.project) && (!task || !ev.task || ev.task === task)) {
        htmx.trigger(document.body, "iwork:changed");
      }
      htmx.trigger(document.body, "iwork:any");
    });
    source.addEventListener("lines", function (e) {
      var ev = {};
      try { ev = JSON.parse(e.data); } catch (_) {}
      if (ev.session) htmx.trigger(document.body, "iwork:lines-" + ev.session);
    });
  }

  // Typing into a form must not be wiped by a refresh of the section it is in;
  // a hidden tab need not poll transcripts.
  document.addEventListener("htmx:beforeRequest", function (e) {
    var active = document.activeElement;
    var typing = active && /INPUT|TEXTAREA|SELECT/.test(active.tagName) && active.value && !(active.type === "checkbox" && active.matches(".cr input, .prsel"));
    // A finding's comment comes filled in: only one being changed holds the page.
    if (typing && active.matches(".cr-draft")) typing = active.id in unsaved;
    if (e.detail.elt.id === "main" && (typing || (active && active.closest(".cr-inline")))) {
      e.preventDefault();
    }
    if (document.hidden && (e.detail.elt.classList.contains("tile-body") || e.detail.elt.id === "tools" || e.detail.elt.id === "side")) {
      e.preventDefault();
    }
    if (e.detail.elt.id === "side" && active && e.detail.elt.contains(active) && active.value) {
      e.preventDefault();
    }
  });

  // Refreshes morph the page in place rather than replace it, so what did not
  // change is not redrawn. What the reader opened or closed, and what they are
  // typing, are theirs: a refresh does not undo them.
  if (window.Idiomorph) {
    Idiomorph.defaults.ignoreActiveValue = true;
    Idiomorph.defaults.callbacks.beforeAttributeUpdated = function (attr, el) {
      return !(attr === "open" && el.tagName === "DETAILS");
    };
    // A file's diff once fetched, and a comment being written on a line, are
    // not in the page the server sends.
    Idiomorph.defaults.callbacks.beforeNodeMorphed = function (el, to) {
      if (!el.classList) return true;
      if (el.classList.contains("cr-hunks") && el.dataset.loaded) return false;
      // Nor is a drawn diagram, which stays while its source does.
      if (el.dataset.mermaid !== undefined && to && to.textContent === el.dataset.mermaid) return false;
      // Nor is what an open menu fetched.
      return !(el.matches(".pop-body[hx-get]") && el.parentNode.open);
    };
    Idiomorph.defaults.callbacks.beforeNodeRemoved = function (el) {
      return !(el.classList && el.classList.contains("cr-inline"));
    };
  }

  // A transcript tile follows its newest lines unless the reader scrolled up
  // in it; that choice survives the tile's polling and the page's refreshes.
  // The tile is laid out bottom-up (column-reverse), so scrollTop 0 is its
  // newest line and scrolling up goes negative.
  var scrolled = {};
  document.addEventListener("scroll", function (e) {
    var t = e.target;
    if (!t.classList || !t.classList.contains("tile-body")) return;
    scrolled[t.id] = t.scrollTop < -24 ? t.scrollTop : null;
  }, true);
  // A task's session opens in a pane beside the master. The pane lives outside
  // #main, so the page's refreshes leave it alone; its tile keeps itself
  // current like any other.
  var peek = null;
  function peekClose() {
    if (!peek) return;
    peek.remove();
    peek = null;
    document.querySelectorAll(".trow.peeking").forEach(function (r) { r.classList.remove("peeking"); });
  }
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-peek]");
    if (b) {
      var same = peek && peek.dataset.session === b.dataset.session;
      peekClose();
      if (same) return;
      peek = document.createElement("aside");
      peek.className = "peek";
      peek.dataset.session = b.dataset.session;
      peek.setAttribute("aria-label", "Task session");
      peek.innerHTML = '<div class="peek-head"><span class="muted">Esc closes</span><button type="button" class="mini quiet peek-x">Close</button></div><div class="peek-body"><p class="quiet-line">Loading…</p></div>';
      document.body.appendChild(peek);
      var row = b.closest(".trow");
      if (row) row.classList.add("peeking");
      htmx.ajax("GET", b.dataset.peek, { target: peek.querySelector(".peek-body"), swap: "innerHTML" }).then(function () {
        if (peek) pinTiles(peek);
        var box = peek && peek.querySelector("form.msgbox textarea");
        if (box) box.focus();
      });
      return;
    }
    if (e.target.closest && e.target.closest(".peek-x")) peekClose();
  });
  document.addEventListener("keydown", function (e) {
    if (e.key === "Escape" && peek && !e.defaultPrevented) peekClose();
  });
  document.addEventListener("htmx:beforeRequest", function (e) {
    if (e.detail.boosted) peekClose();
  });

  // A run of calls the reader opened stays open through the tile's polling.
  var openRuns = {};
  document.addEventListener("toggle", function (e) {
    var d = e.target;
    var t = d.matches && d.matches("details.calls") && d.closest(".tile-body");
    if (!t) return;
    var k = t.id + "|" + d.dataset.key;
    if (d.open) openRuns[k] = true;
    else delete openRuns[k];
  }, true);
  function pinTiles(root) {
    root.querySelectorAll(".tile-body").forEach(function (t) {
      t.querySelectorAll("details.calls:not([open])").forEach(function (d) {
        if (openRuns[t.id + "|" + d.dataset.key]) d.open = true;
      });
      var at = scrolled[t.id];
      t.scrollTop = at == null ? 0 : at;
    });
  }

  // What the reader opened (a clamped row, a folded section) or ticked
  // survives the live refreshes, which would otherwise reset it every few
  // seconds.
  var opened = {};
  var folded = {};
  // Keyed by page as well: plans and reviews reuse ids like step-2, and the
  // map outlives a boosted navigation.
  function fk(d) { return location.pathname + "#" + d.id; }

  function markLong(root) {
    root.querySelectorAll(".clamp").forEach(function (c) {
      if (opened[c.dataset.key]) c.classList.add("open");
      if (c.scrollHeight > c.clientHeight + 1 || c.scrollWidth > c.clientWidth + 1 || c.classList.contains("open")) c.classList.add("long");
    });
    root.querySelectorAll("details[id]").forEach(function (d) {
      if (fk(d) in folded) d.open = folded[fk(d)];
    });
    syncSel();
  }

  document.addEventListener("click", function (e) {
    if (e.target.closest && e.target.closest(".flash-x")) {
      e.target.closest(".flash").remove();
      return;
    }
    var c = e.target.closest && e.target.closest(".clamp.long");
    if (!c || e.target.closest("a, summary, button, form, input") || window.getSelection().toString()) return;
    c.classList.toggle("open");
    opened[c.dataset.key] = c.classList.contains("open");
  });

  document.addEventListener("toggle", function (e) {
    if (e.target.tagName === "DETAILS" && e.target.id) folded[fk(e.target)] = e.target.open;
  }, true);

  // A command an agent asks you to run is copied, never run for you.
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-copy]");
    if (!b || !navigator.clipboard) return;
    navigator.clipboard.writeText(b.dataset.copy).then(function () {
      var was = b.textContent;
      b.textContent = "copied";
      setTimeout(function () { b.textContent = was; }, 1500);
    }).catch(function () {});
  });

  // Moving to another page swaps #main and, out of band, the sidebar; what is
  // outside them (the top bar, the switcher, the drawer and a running stream)
  // is never touched. A refresh swaps #main too, and leaves the reader where
  // they were.
  var keepY = null;
  var sideY = null;
  var kept = null;
  var navReq = null;

  function navigated(d) {
    return !!(d.boosted || (d.requestConfig && d.requestConfig.headers && d.requestConfig.headers["X-Iwork-Nav"]));
  }

  // A control a swap redraws is found again by what it does, so focus stays.
  function focusKey(el) {
    if (el.id) return "#" + el.id;
    var f = el.closest("form");
    var d = el.closest("details[id]");
    var k = el.closest("[data-key]");
    return [el.tagName, el.getAttribute("name") || "", el.getAttribute("hx-post") || "", f ? f.getAttribute("hx-post") || f.getAttribute("action") || "" : "",
      d ? d.id : "", k ? k.dataset.key : "", el.value || el.textContent.trim()].join("|");
  }
  function findFocus(root, key) {
    var all = root.querySelectorAll("button, input, select, textarea, summary, a[href]");
    for (var i = 0; i < all.length; i++) if (focusKey(all[i]) === key) return all[i];
    return null;
  }

  document.addEventListener("htmx:beforeRequest", function (e) {
    var d = e.detail;
    if (!d.boosted) return;
    // A link to another site is not the panel's to swap in.
    if (new URL(d.pathInfo.finalRequestPath, location.href).origin !== location.origin) {
      e.preventDefault();
      window.open(d.pathInfo.finalRequestPath, "_blank", "noopener");
      return;
    }
    // Only the last page asked for may arrive.
    if (navReq) navReq.abort();
    navReq = d.xhr;
  });
  document.addEventListener("htmx:sendError", function (e) {
    if (e.detail.boosted) location.href = e.detail.pathInfo.finalRequestPath;
  });

  document.addEventListener("htmx:beforeSwap", function (e) {
    var d = e.detail;
    // The page a link or form asked for is shown whatever its status; a
    // background action that is refused is told beside its control instead.
    if (d.boosted && d.xhr.status >= 400) {
      d.shouldSwap = true;
      d.isError = false;
    }
    // A hidden page cannot play the cross-fade, and htmx would report it as an error.
    if (document.hidden && navigated(d)) d.swapOverride = "outerHTML";
    var t = d.target;
    if (!t) return;
    if (t.id === "main" && !navigated(d)) keepY = window.scrollY;
    if (t.id === "side") sideY = t.scrollTop;
    var a = document.activeElement;
    kept = !navigated(d) && a && a !== document.body && t.contains(a) ? { target: t, key: focusKey(a), row: !!a.closest("li, tr") && t.id !== "main" } : null;
  });
  document.addEventListener("htmx:oobBeforeSwap", function (e) {
    if (e.detail.target && e.detail.target.id === "side") sideY = e.detail.target.scrollTop;
  });

  function enhance() {
    restoreDrafts(document);
    markLong(document);
    pinTiles(document);
    applyNav(document);
    applyFilter();
    applyTab();
    applyPRGroup();
  }

  // The PRs page remembers how Your open PRs are grouped; a ?group= in the
  // address wins, and the page replaces its own URL so Back does not return
  // to the ungrouped one.
  var prGroupKey = "iwork.prgroup";
  function applyPRGroup() {
    var seg = document.getElementById("pr-group");
    if (!seg || seg.dataset.explicit) return;
    var want = null;
    try { want = localStorage.getItem(prGroupKey); } catch (_) {}
    var link = want === "project" && seg.querySelector('a[data-group="project"]:not(.on)');
    if (link) setTimeout(function () { link.click(); }, 0);
  }
  document.addEventListener("click", function (e) {
    var a = e.target.closest && e.target.closest("#pr-group a[data-group]");
    if (a) try { localStorage.setItem(prGroupKey, a.dataset.group); } catch (_) {}
  });

  // The reader arrives at the top of a page they opened, or at the part of it
  // the link named; one with a conversation on it ends at its newest line.
  function arrive() {
    setMenu(false);
    planTabs(true);
    var at = location.hash && document.getElementById(decodeURIComponent(location.hash.slice(1)));
    if (at) at.scrollIntoView();
    else window.scrollTo(0, document.querySelector(".fullbody") ? document.body.scrollHeight : 0);
  }

  document.addEventListener("htmx:afterSettle", function (e) {
    var d = e.detail;
    var t = d.elt;
    if (kept && kept.target === d.target) {
      var root = e.target && e.target.nodeType === 1 ? e.target : document;
      var f = findFocus(root, kept.key) || (kept.row && root.querySelector(".acts button, .acts summary"));
      if (f && (document.activeElement === document.body || !document.contains(document.activeElement))) f.focus({ preventScroll: true });
      kept = null;
    }
    if (t.classList && t.classList.contains("tile-body")) {
      pinTiles(t.parentNode);
      return;
    }
    enhance();
    var side = document.getElementById("side");
    if (sideY !== null && side) side.scrollTop = sideY;
    sideY = null;
    if (navigated(d)) {
      keepY = null;
      arrive();
    } else if (keepY !== null && t.id === "main") {
      if (window.scrollY !== keepY) window.scrollTo(0, keepY);
      keepY = null;
    }
  });

  // Back and Forward bring the page's section back from htmx's cache; what the
  // cache holds is as old as it was left, so the page asks for the current one.
  document.addEventListener("htmx:historyRestore", function () {
    enhance();
    setMenu(false);
    htmx.trigger(document.body, "iwork:changed");
    htmx.trigger(document.body, "iwork:any");
  });
  document.addEventListener("htmx:beforeHistorySave", function (e) {
    e.detail.historyElt.querySelectorAll(".flash.inl, .pending").forEach(function (x) {
      if (x.classList.contains("pending")) x.classList.remove("pending");
      else x.remove();
    });
  });

  document.addEventListener("DOMContentLoaded", function () {
    enhance();
    planTabs(true);
    if (document.querySelector(".fullbody")) window.scrollTo(0, document.body.scrollHeight);
  });

  // Moves to a page the way a link does: only #main and the sidebar change.
  function go(url) {
    var a = document.getElementById("go");
    if (!a || !window.htmx) {
      location.href = url;
      return;
    }
    // htmx reads a link's href when it processes it, so it must do so again.
    a.setAttribute("href", url);
    htmx.process(a);
    a.click();
  }

  // The assistant drawer, on every page. It holds one conversation at a time;
  // opened after a page load it returns to the last one if that was active in
  // the last half hour. A running turn streams over SSE (text as it is said,
  // the tool it is in); when it ends the finished conversation is read from
  // the transcript once.
  var drawer = document.getElementById("as-drawer");
  var asConv = document.getElementById("as-conv");
  var asq = document.getElementById("as-q");
  var asModel = document.getElementById("as-model");
  var asJump = document.getElementById("as-jump");
  var asHist = document.getElementById("as-history");
  var asTray = document.getElementById("as-tray");
  // The proposals expanded in the tray, by id, kept across the reloads that
  // follow every turn and every Start.
  var asOpen = {};
  var asLastKey = "iwork.assistant.last";
  var asLastFor = 30 * 60 * 1000;
  var asThread = "";
  var asStream = null;
  var asBusy = false;
  var asFollow = true;
  var asBlocks = 0;
  var asLoads = 0;
  var asDoing = "";
  var asEmpty = asConv.innerHTML;

  function drawerOpen() {
    drawer.classList.add("on");
    document.getElementById("ask-open").setAttribute("aria-expanded", "true");
    if (!asq.disabled) asq.focus();
  }
  function drawerClose() {
    drawer.classList.remove("on");
    asHist.hidden = true;
    document.getElementById("ask-open").setAttribute("aria-expanded", "false");
  }
  function toEnd() {
    asConv.scrollTop = asConv.scrollHeight;
    asFollow = true;
    asJump.hidden = true;
  }
  // The list follows the newest message unless the reader scrolled up.
  function keepFollowing() {
    if (asFollow) toEnd();
    else asJump.hidden = false;
  }
  asConv.addEventListener("scroll", function () {
    asFollow = asConv.scrollTop + asConv.clientHeight >= asConv.scrollHeight - 40;
    if (asFollow) asJump.hidden = true;
  });
  asJump.addEventListener("click", toEnd);

  // The activity line: the tool the turn is in, else what it is doing.
  function showDoing() {
    var l = document.getElementById("as-live");
    if (!l) return;
    var said = l.querySelector(".as-now").textContent.trim();
    l.querySelector(".as-doing").textContent = (asDoing || (said ? "writing" : "thinking")) + "…";
  }
  function setBusy(b) {
    asBusy = b;
    document.getElementById("as-send").hidden = b;
    document.getElementById("as-stop").hidden = !b;
    document.getElementById("as-stop").disabled = false;
  }
  function setTitle(t) {
    document.getElementById("as-title").textContent = t || "Ask iwork";
  }
  function closeStream() {
    if (asStream) asStream.close();
    asStream = null;
  }
  function convRoot() {
    var r = asConv.querySelector(".as-thread");
    if (!r) {
      asConv.textContent = "";
      r = el("div", "as-thread");
      asConv.appendChild(r);
    }
    return r;
  }
  function liveEl() {
    var l = document.getElementById("as-live");
    if (!l) {
      l = el("div", "as-live");
      l.id = "as-live";
      l.appendChild(el("div", "as-frozen"));
      l.appendChild(el("div", "as-now"));
      l.appendChild(el("div", "as-doing", "thinking…"));
      convRoot().appendChild(l);
    }
    return l;
  }
  function convFailed(text) {
    var l = document.getElementById("as-live");
    if (l) l.remove();
    convRoot().appendChild(el("p", "error as-err", text));
    setBusy(false);
    keepFollowing();
  }
  function rememberConv() {
    if (!asThread) return;
    try { localStorage.setItem(asLastKey, JSON.stringify({ id: asThread, at: Date.now() })); } catch (_) {}
  }
  function forgetConv() {
    try { localStorage.removeItem(asLastKey); } catch (_) {}
  }
  function lastConv() {
    try {
      var l = JSON.parse(localStorage.getItem(asLastKey));
      if (l && l.id && Date.now() - l.at < asLastFor) return l.id;
    } catch (_) {}
    return "";
  }

  // The proposals still to be decided sit in the tray above the box; the
  // conversation fragment carries them, and they move out of it here.
  function reviewSet(tr, open) {
    var b = tr.querySelector("[data-review]");
    tr.querySelector(".tr-more").hidden = !open;
    b.setAttribute("aria-expanded", open ? "true" : "false");
    b.textContent = open ? "Hide" : "Review";
    if (open) asOpen[tr.dataset.act] = true;
    else delete asOpen[tr.dataset.act];
  }
  function showAct(id) {
    var tr = document.getElementById("tr-" + id);
    if (!tr) return;
    reviewSet(tr, true);
    tr.scrollIntoView({ block: "nearest" });
    tr.classList.remove("hl");
    void tr.offsetWidth;
    tr.classList.add("hl");
  }
  function takeTray() {
    var src = asConv.querySelector(".as-tray-src");
    asTray.innerHTML = src ? src.innerHTML : "";
    if (src) src.remove();
    asTray.hidden = !asTray.children.length;
    asTray.querySelectorAll(".tr").forEach(function (tr) {
      if (asOpen[tr.dataset.act]) reviewSet(tr, true);
    });
  }

  function newConv() {
    closeStream();
    asLoads++;
    asDoing = "";
    asThread = "";
    asBlocks = 0;
    asOpen = {};
    forgetConv();
    asConv.innerHTML = asEmpty;
    takeTray();
    asHist.hidden = true;
    setBusy(false);
    setTitle("");
    asq.value = "";
    growBox();
    toEnd();
  }

  // load shows a conversation as the transcript has it, and follows it when a
  // turn is still running in it.
  function loadConv(id, keepPlace, quiet) {
    var n = ++asLoads;
    closeStream();
    return fetch("/assistant/" + encodeURIComponent(id), { credentials: "same-origin" })
      .then(function (r) { return r.ok ? r.text() : Promise.reject(new Error(r.status === 404 ? "That conversation is gone." : "Could not load it.")); })
      .then(function (html) {
        if (n !== asLoads) return;
        var was = asFollow, top = asConv.scrollTop;
        asThread = id;
        asConv.innerHTML = html;
        takeTray();
        rememberConv();
        var r = asConv.querySelector(".as-thread");
        asBlocks = +r.dataset.blocks || 0;
        setTitle(r.dataset.title);
        var running = !!r.dataset.running;
        setBusy(running);
        if (keepPlace && !was) {
          asConv.scrollTop = top;
          asFollow = false;
          asJump.hidden = false;
        } else {
          toEnd();
        }
        if (running) followTurn(id);
      })
      .catch(function (err) {
        if (n !== asLoads) return;
        if (quiet) forgetConv();
        else convFailed(err.message || "Could not load it.");
      });
  }

  function followTurn(id) {
    closeStream();
    var es = new EventSource("/assistant/" + encodeURIComponent(id) + "/stream");
    asStream = es;
    function listen(name, fn) {
      es.addEventListener(name, function (e) {
        if (asStream !== es) return;
        var d = {};
        try { d = JSON.parse(e.data); } catch (_) {}
        fn(d);
      });
    }
    // A reconnect starts from a snapshot; if blocks ended since what is on
    // screen was read, what is on screen is stale, so read it again.
    listen("snapshot", function (d) {
      if (d.blocks !== asBlocks) {
        loadConv(id, true);
        return;
      }
      liveEl().querySelector(".as-now").textContent = d.live;
      asDoing = d.doing;
      showDoing();
      setBusy(true);
      keepFollowing();
    });
    listen("delta", function (d) {
      liveEl().querySelector(".as-now").textContent += d.text;
      if (!asDoing) showDoing();
      keepFollowing();
    });
    listen("block", function (d) {
      var l = liveEl();
      var now = l.querySelector(".as-now");
      if (now.textContent.trim()) l.querySelector(".as-frozen").appendChild(el("div", "", now.textContent));
      now.textContent = "";
      asBlocks = d.blocks;
      keepFollowing();
    });
    listen("doing", function (d) {
      liveEl();
      asDoing = d.text;
      showDoing();
    });
    listen("done", function () {
      closeStream();
      loadConv(id, true);
    });
  }

  function sendAsk(text, fresh) {
    text = text.trim();
    if (!text || (asBusy && !fresh)) return;
    if (fresh) newConv();
    var r = convRoot();
    r.appendChild(el("div", "as-me")).appendChild(el("div", "as-bubble", text));
    liveEl();
    setBusy(true);
    if (!asThread) setTitle(text.length > 60 ? text.slice(0, 60) + "…" : text);
    toEnd();
    var params = new URLSearchParams({ prompt: text, thread: asThread });
    if (asModel.value) params.set("model", asModel.value);
    post("/assistant", params).then(function (res) {
      if (!res.ok) {
        asq.value = text;
        growBox();
        convFailed(res.text || "That did not work.");
        return;
      }
      asThread = res.text;
      asBlocks = 0;
      rememberConv();
      // The turn did not start; the conversation says why.
      if (res.notice) loadConv(asThread, true);
      else followTurn(asThread);
    });
  }
  function ask(text) {
    drawerOpen();
    sendAsk(text, true);
  }

  function growBox() {
    asq.style.height = "auto";
    asq.style.height = asq.scrollHeight + asq.offsetHeight - asq.clientHeight + "px";
  }
  asq.addEventListener("input", growBox);

  document.getElementById("as-form").addEventListener("submit", function (e) {
    e.preventDefault();
    var t = asq.value;
    if (!t.trim() || asBusy) return;
    asq.value = "";
    growBox();
    sendAsk(t, false);
  });
  document.getElementById("as-stop").addEventListener("click", function (e) {
    e.currentTarget.disabled = true;
    if (asThread) post("/assistant/" + encodeURIComponent(asThread) + "/stop", new URLSearchParams());
  });
  document.getElementById("as-new").addEventListener("click", function () {
    newConv();
    if (!asq.disabled) asq.focus();
  });
  document.getElementById("as-close").addEventListener("click", drawerClose);
  // Opening by hand returns to the last conversation, if it is recent and
  // none is open yet; the launcher and the switcher's Ask start a new one.
  function drawerToggle() {
    if (drawer.classList.contains("on")) {
      drawerClose();
      return;
    }
    drawerOpen();
    var id = !asThread && lastConv();
    if (id) loadConv(id, false, true);
  }
  document.getElementById("ask-open").addEventListener("click", drawerToggle);

  // A link to a conversation (an inbox row's proposal) opens it here, with
  // that proposal expanded. Opened in a new page it carries the id in the URL,
  // which is dropped as soon as it is read.
  function openThread(id, act) {
    drawerOpen();
    if (act) asOpen[act] = true;
    loadConv(id).then(function () { if (act) showAct(act); });
  }
  document.addEventListener("click", function (e) {
    var a = e.target.closest && e.target.closest("a[data-thread]");
    if (!a || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    openThread(a.dataset.thread, a.dataset.act);
  });
  (function () {
    var q = new URLSearchParams(location.search);
    var id = q.get("thread");
    if (!id) return;
    var act = q.get("act");
    q.delete("thread");
    q.delete("act");
    history.replaceState(null, "", location.pathname + (q.toString() ? "?" + q : "") + location.hash);
    openThread(id, act);
  })();

  document.addEventListener("click", function (e) {
    var t = e.target.closest && e.target.closest("[data-review], button.as-mark[data-act]");
    if (!t) return;
    if (t.dataset.review) {
      var tr = t.closest(".tr");
      reviewSet(tr, tr.querySelector(".tr-more").hidden);
    } else {
      showAct(t.dataset.act);
    }
  });
  document.getElementById("as-hist").addEventListener("click", function () {
    var open = asHist.hidden;
    asHist.hidden = !open;
    this.setAttribute("aria-expanded", open ? "true" : "false");
    if (!open) return;
    fetch("/assistant/threads", { credentials: "same-origin" })
      .then(function (r) { return r.text(); })
      .then(function (html) { asHist.querySelector("ul").innerHTML = html; })
      .catch(function () {});
  });
  asHist.addEventListener("click", function (e) {
    var b = e.target.closest(".as-th");
    if (!b) return;
    asHist.hidden = true;
    document.getElementById("as-hist").setAttribute("aria-expanded", "false");
    loadConv(b.dataset.thread);
  });

  // Enter sends from either box, Shift+Enter is a new line. The one on Now
  // always starts a new conversation; the drawer's own continues the open one.
  document.addEventListener("keydown", function (e) {
    var q = e.target;
    if ((q.id !== "as-q" && q.id !== "as-launch-q") || e.key !== "Enter" || e.shiftKey || e.isComposing) return;
    e.preventDefault();
    if (q.value.trim() && q.form.requestSubmit) q.form.requestSubmit();
  });
  document.addEventListener("submit", function (e) {
    if (e.target.id !== "as-launch") return;
    e.preventDefault();
    var q = document.getElementById("as-launch-q");
    var t = q.value;
    if (!t.trim()) return;
    q.value = "";
    ask(t);
  });

  // A proposal's buttons act in place, and the conversation is read again to
  // show it as it now is. Start sends the model and effort its dropdowns show.
  document.addEventListener("submit", function (e) {
    var f = e.target;
    if (!f.closest || !f.closest(".tr")) return;
    e.preventDefault();
    var b = e.submitter;
    var row = f.closest(".tr");
    var was = b ? b.textContent : "";
    // Starting makes worktrees and opens the agent: that takes seconds, and a
    // button that looks untouched meanwhile reads as nothing having happened.
    var starting = /\/start$/.test(f.action);
    if (b) {
      b.disabled = true;
      b.textContent = starting ? "Starting…" : "…";
    }
    if (starting && row) row.classList.add("busy");
    post(f.action, new URLSearchParams(new FormData(f))).then(function (r) {
      if (b) {
        b.disabled = false;
        b.textContent = was;
      }
      if (row) row.classList.remove("busy");
      if (r.notice) say(toast, r.notice, 8000);
      if (!r.ok) {
        say(toast, r.text || "That did not work.", 8000);
        return;
      }
      if (asThread) loadConv(asThread, true);
    });
  });

  // The model picked last stays picked, on this browser only.
  try {
    var savedModel = localStorage.getItem("iwork.assistant.model");
    if (savedModel && asModel.querySelector('option[value="' + CSS.escape(savedModel) + '"]')) asModel.value = savedModel;
  } catch (_) {}
  asModel.addEventListener("change", function () {
    try { localStorage.setItem("iwork.assistant.model", asModel.value); } catch (_) {}
  });

  // Links to other sites (GitHub, previews) open beside the panel, not in place
  // of it; this covers the ones inside rendered markdown too.
  document.addEventListener("click", function (e) {
    var a = e.target.closest && e.target.closest("a[href]");
    if (!a || a.target || a.origin === location.origin || !/^https?:$/.test(a.protocol)) return;
    a.target = "_blank";
    a.rel = "noopener noreferrer";
  }, true);

  // A filter box narrows a list of checkboxes; ticked ones stay visible.
  document.addEventListener("input", function (e) {
    var id = e.target.dataset && e.target.dataset.filter;
    if (!id) return;
    var q = e.target.value.trim().toLowerCase();
    document.querySelectorAll("#" + id + " label.choice").forEach(function (l) {
      l.hidden = q !== "" && !l.querySelector("input").checked && l.textContent.toLowerCase().indexOf(q) < 0;
    });
  });

  var bar = document.getElementById("selbar");
  var toast = document.getElementById("toast");
  var sel = { todo: {}, entry: {} };
  var lastTick = null;
  var timers = {};

  function say(el, text, ms) {
    el.textContent = text;
    el.hidden = !text;
    clearTimeout(timers[el.id || "bar"]);
    if (text && ms) timers[el.id || "bar"] = setTimeout(function () { say(el, ""); renderBar(); }, ms);
  }

  function ticks(t, root) {
    return Array.prototype.slice.call((root || document).querySelectorAll('input.sel[data-t="' + t + '"]'));
  }

  function groupOf(el) {
    return el.closest(".wg, details.decisions, .ib-g, .panel, table");
  }

  // A list's header box ticks the list's own rows; the ones in its "waiting on"
  // groups have their own.
  function listTicks(all) {
    var root = groupOf(all);
    var inGroup = root.classList.contains("wg");
    return ticks(all.dataset.t, root).filter(function (b) { return inGroup || !b.closest(".wg"); });
  }

  function setSelAll(all) {
    var l = listTicks(all);
    var n = l.filter(function (b) { return b.checked; }).length;
    all.checked = l.length > 0 && n === l.length;
    all.indeterminate = n > 0 && n < l.length;
  }

  function renderBar() {
    var nt = Object.keys(sel.todo).length;
    var ne = Object.keys(sel.entry).length;
    var msg = bar.querySelector(".msg").textContent;
    bar.hidden = !(nt + ne) && !msg;
    bar.querySelector(".n").textContent = nt + ne ? nt + ne + " selected" : "";
    bar.querySelector('[data-g="todo"]').hidden = !nt;
    bar.querySelector('[data-g="entry"]').hidden = !ne;
    bar.querySelector('[data-do="clear"]').hidden = !(nt + ne);
  }

  function setPick(t, id, on) {
    if (on) sel[t][id] = true;
    else delete sel[t][id];
    ticks(t).forEach(function (b) { if (b.value === id) b.checked = on; });
  }

  // After a swap: re-tick what was selected, and forget what is gone.
  function syncSel() {
    ["todo", "entry"].forEach(function (t) {
      var present = {};
      ticks(t).forEach(function (b) {
        present[b.value] = true;
        b.checked = !!sel[t][b.value];
      });
      Object.keys(sel[t]).forEach(function (id) { if (!present[id]) delete sel[t][id]; });
    });
    document.querySelectorAll("input.selall").forEach(setSelAll);
    renderBar();
  }

  function picked() {
    document.querySelectorAll("input.selall").forEach(setSelAll);
    renderBar();
  }

  document.addEventListener("click", function (e) {
    var b = e.target;
    if (!b.matches || !b.matches("input.sel")) return;
    var t = b.dataset.t;
    if (e.shiftKey && lastTick && lastTick !== b && lastTick.dataset.t === t && document.contains(lastTick)) {
      var root = groupOf(b);
      var l = ticks(t, root);
      var i = l.indexOf(b);
      var j = l.indexOf(lastTick);
      if (i >= 0 && j >= 0) {
        l.slice(Math.min(i, j), Math.max(i, j) + 1).forEach(function (x) { setPick(t, x.value, b.checked); });
      }
    }
    setPick(t, b.value, b.checked);
    lastTick = b;
    picked();
  });

  // New task's template follows the project chosen, each project's default on
  // its option, until the operator picks a template themselves.
  document.addEventListener("change", function (e) {
    var a = e.target;
    if (!a.matches) return;
    if (a.matches("select[data-follow-project]")) {
      a.dataset.touched = "1";
      return;
    }
    if (!a.matches("select[name=project]") || !a.form) return;
    var t = a.form.querySelector("select[data-follow-project]");
    var o = a.options[a.selectedIndex];
    if (t && !t.dataset.touched && o && o.dataset.template) t.value = o.dataset.template;
  });

  // A model picker lists the chosen agent CLI's models; Other takes a typed id.
  function modelOther(sel) {
    var o = sel.parentNode.querySelector("input.model-other");
    if (!o) return;
    var on = sel.value === "__other";
    o.hidden = !on;
    o.required = on;
    if (on) o.focus();
  }
  document.addEventListener("change", function (e) {
    var a = e.target;
    if (!a.matches) return;
    if (a.matches("select[name=model], select.model-pick")) return modelOther(a);
    if (!a.matches("select[name=agent]") || !a.form) return;
    var m = a.form.querySelector("select[data-models]");
    if (!m) return;
    var list;
    try { list = JSON.parse(m.dataset.models)[a.value] || []; } catch (_) { return; }
    var was = m.value, blank = m.options[0];
    m.replaceChildren(blank);
    list.forEach(function (c) { m.add(new Option(c[1], c[0])); });
    m.add(new Option("Other…", "__other"));
    m.value = list.some(function (c) { return c[0] === was; }) ? was : "";
    modelOther(m);
  });

  document.addEventListener("change", function (e) {
    var a = e.target;
    if (!a.matches || !a.matches("input.selall")) return;
    listTicks(a).forEach(function (b) { setPick(b.dataset.t, b.value, a.checked); });
    picked();
  });

  function post(url, params) {
    return fetch(url, { method: "POST", body: params, credentials: "same-origin", headers: { "X-Iwork-Fetch": "1" } })
      .then(function (r) {
        return r.text().then(function (text) {
          var notice = r.headers.get("X-Iwork-Notice");
          return { ok: r.ok, text: text.trim(), notice: notice ? decodeURIComponent(notice.replace(/\+/g, " ")) : "" };
        });
      })
      .catch(function () { return { ok: false, text: "Could not reach the server.", notice: "" }; });
  }

  // Actions are hx-post forms and buttons: they post in the background and the
  // server answers with the row to put in the old one's place, or with an
  // event when more of the page changed. What a row asks for is not in its
  // markup, so it is added here.
  document.addEventListener("htmx:configRequest", function (e) {
    var d = e.detail;
    var elt = d.elt;
    if (d.verb !== "post" || !elt.closest) return;
    var li = elt.closest("[data-row]");
    if (li && !elt.dataset.bulk) d.parameters.row = li.dataset.row;
    if (elt.dataset.bulk) d.parameters[elt.dataset.bulk] = Object.keys(sel[elt.dataset.bulk]);
  });

  // The page shows what the action will do before the server says so, and
  // takes it back if it is refused. Each change returns how to undo itself.
  function status(li, cls) {
    var was = li.className;
    li.classList.remove("s-open", "s-done", "s-dropped");
    li.classList.add(cls);
    return function () { li.className = was; };
  }
  function queued(li, on) {
    var clamp = li.querySelector(".clamp");
    if (!clamp) return function () {};
    var gone = Array.prototype.slice.call(clamp.querySelectorAll(on ? ".badge.working, .badge.queued, .badge.unqueued" : ".badge.working, .badge.queued"));
    gone.forEach(function (b) { b.style.display = "none"; });
    var add = null;
    if (on || li.classList.contains("q")) {
      add = el("span", "badge " + (on ? "queued" : "unqueued"), on ? "queued" : "not queued");
      var last = clamp.lastChild;
      clamp.insertBefore(add, last && last.nodeType === 3 ? last : null);
      clamp.insertBefore(document.createTextNode(" "), last && last.nodeType === 3 ? last : null);
    }
    return function () {
      gone.forEach(function (b) { b.style.display = ""; });
      if (add) {
        if (add.nextSibling && add.nextSibling.nodeType === 3 && add.nextSibling.nodeValue === " ") add.nextSibling.remove();
        add.remove();
      }
    };
  }
  var optimistic = {
    done: function (li) { return status(li, "s-done"); },
    drop: function (li) { return status(li, "s-dropped"); },
    reopen: function (li) { return status(li, "s-open"); },
    queue: function (li) { return queued(li, true); },
    release: function (li) { return queued(li, true); },
    unqueue: function (li) { return queued(li, false); },
    revoke: function (li) {
      var was = li.className;
      li.classList.add("inactive");
      return function () { li.className = was; };
    },
  };

  function rowOf(x) {
    return x.closest("li, tr");
  }
  // Applies one action to a row; the row is out of reach of clicks until the
  // server answers.
  function apply(kind, row) {
    var undo = optimistic[kind](row);
    row.classList.add("pending");
    return { row: row, undo: function () { undo(); row.classList.remove("pending"); } };
  }

  function shut(pop) {
    pop.open = false;
    folded[fk(pop)] = false;
  }
  // A menu fetches what it shows when it opens, not when it closes.
  document.addEventListener("htmx:beforeRequest", function (e) {
    var elt = e.detail.elt;
    if (elt.matches && elt.matches(".pop-body[hx-get]") && !elt.parentNode.open) e.preventDefault();
  });
  // A request's changes, kept on its element until it is answered.
  function begin(elt) {
    var rec = { items: [], close: null };
    var pop = elt.closest("details.pop, details.kp, details.np, details.up") || (elt.matches("form[data-reset]") && elt.closest("details[id]"));
    if (pop && pop.open) {
      rec.close = pop;
      // A slow one stays open, its button at work, until the server answers.
      rec.slow = !!elt.querySelector("button[data-doing]");
      if (!rec.slow) shut(pop);
    }
    var kind = elt.dataset.opt;
    if (kind && elt.dataset.bulk) {
      var seen = [];
      ticks(elt.dataset.bulk).forEach(function (b) {
        var row = b.checked && rowOf(b);
        if (row && seen.indexOf(row) < 0) {
          seen.push(row);
          var it = apply(kind, row);
          it.id = b.value;
          rec.items.push(it);
        }
      });
    } else if (kind && rowOf(elt)) {
      rec.items.push(apply(kind, rowOf(elt)));
    }
    elt._rec = rec;
  }
  function revert(elt, only) {
    var rec = elt._rec;
    if (!rec) return;
    rec.items.forEach(function (it) {
      if (!only || only[it.id]) it.undo();
    });
    if (rec.close && !only) {
      rec.close.open = true;
      folded[fk(rec.close)] = true;
    }
  }

  // A pressed button shows it is at work until the server answers, and a second
  // press does nothing. A refresh in between redraws the page, so it is shown again.
  var busy = [];
  function pressed(d) {
    var elt = d.elt;
    if (elt.matches("button")) return elt;
    if (!elt.matches("form")) return null;
    var ev = d.requestConfig && d.requestConfig.triggeringEvent;
    return (ev && ev.submitter) || elt.querySelector("button:not([type=button])");
  }
  function showBusy(b) {
    b.btn.setAttribute("aria-busy", "true");
    if (b.btn.dataset.doing && b.btn.textContent !== b.btn.dataset.doing) {
      b.label = b.btn.textContent;
      b.btn.textContent = b.btn.dataset.doing;
    }
  }
  document.addEventListener("htmx:beforeRequest", function (e) {
    var d = e.detail;
    if (e.defaultPrevented || !d.requestConfig || d.requestConfig.verb !== "post" || !d.elt.matches) return;
    var btn = pressed(d);
    if (!btn) return;
    if (btn.getAttribute("aria-busy") === "true" || busy.some(function (b) { return b.btn === btn; })) {
      e.preventDefault();
      e.stopImmediatePropagation();
      return;
    }
    // Later listeners may still turn the request down.
    var b = { btn: btn, xhr: d.xhr };
    setTimeout(function () {
      if (e.defaultPrevented || b.done) return;
      busy.push(b);
      showBusy(b);
    }, 0);
    d.xhr.addEventListener("loadend", function () {
      b.done = true;
      // What was sent is gone from the page after its next refresh; until then
      // the button must not invite a second press.
      if (btn.dataset.doing && d.xhr.status >= 200 && d.xhr.status < 300) setTimeout(release, 3000, b);
      else release(b);
    });
  }, true);
  function release(b) {
    if (busy.indexOf(b) < 0) return;
    busy = busy.filter(function (x) { return x !== b; });
    b.btn.removeAttribute("aria-busy");
    if (b.label && b.btn.textContent === b.btn.dataset.doing) b.btn.textContent = b.label;
  }
  document.addEventListener("htmx:afterSettle", function () { busy.forEach(showBusy); });

  // Where a row's refusal is told: beside its text, since the cell its buttons
  // are in is narrow.
  function hostOf(elt) {
    var row = rowOf(elt);
    if (row && row.tagName === "TR") return row.querySelector("td.wrap") || elt.closest("td");
    return row || elt.closest("form") || elt;
  }
  function clearErrors(host) {
    host.querySelectorAll(".flash.inl").forEach(function (x) { x.remove(); });
  }
  // A refusal is told next to what was pressed, in the flash style.
  function showError(elt, text) {
    if (elt.closest("#selbar")) {
      say(bar.querySelector(".msg"), text, 8000);
      renderBar();
      return;
    }
    var host = hostOf(elt);
    clearErrors(host);
    var box = el("div", "flash inl");
    box.setAttribute("role", "alert");
    box.appendChild(el("span", "", text));
    var x = el("button", "mini quiet flash-x", "dismiss");
    x.type = "button";
    box.appendChild(x);
    host.appendChild(box);
  }

  document.addEventListener("htmx:beforeRequest", function (e) {
    var d = e.detail;
    var elt = d.elt;
    if (!d.requestConfig || d.requestConfig.verb !== "post" || !elt.closest) return;
    if (!elt.closest("#selbar")) clearErrors(hostOf(elt));
    if (elt.dataset.bulk) {
      var msg = bar.querySelector(".msg");
      var need = elt.dataset.needs && bar.querySelector(elt.dataset.needs);
      if (!Object.keys(sel[elt.dataset.bulk]).length || (elt.tagName === "SELECT" && !elt.value)) {
        e.preventDefault();
      } else if (need && !need.value.trim()) {
        e.preventDefault();
        say(msg, need.dataset.say, 6000);
        renderBar();
      }
      if (e.defaultPrevented) {
        if (elt.tagName === "SELECT") elt.value = "";
        return;
      }
    }
    begin(elt);
  });

  document.addEventListener("htmx:afterRequest", function (e) {
    var d = e.detail;
    var elt = d.elt;
    if (!d.requestConfig || d.requestConfig.verb !== "post" || !elt.matches) return;
    // Any refused post says why beside what was pressed; before, only the
    // ones tracked here did, and a refused merge looked like nothing at all.
    if (!elt._rec) {
      if (!d.successful && !d.boosted && !elt.closest("#selbar") && !elt.matches("form.msgbox")) {
        showError(elt, d.xhr.status ? d.xhr.responseText.trim() || "That did not work." : "Could not reach the server.");
      }
      return;
    }
    if (d.successful) {
      if (elt._rec.slow) shut(elt._rec.close);
      if (elt.matches("form[data-reset]")) elt.reset();
      return;
    }
    revert(elt);
    showError(elt, d.xhr.status ? d.xhr.responseText.trim() || "That did not work." : "Could not reach the server.");
  });

  document.addEventListener("iwork:notice", function (e) {
    say(toast, e.detail.message, 8000);
  });

  // The server says how a bulk action went: the ones it refused are taken back,
  // the rest leave the selection.
  document.addEventListener("iwork:bulk", function (e) {
    var elt = e.detail.elt;
    var t = elt.dataset.bulk;
    var failed = {};
    (e.detail.failed || []).forEach(function (id) { failed[id] = true; });
    revert(elt, failed);
    if (elt._rec) elt._rec.items.forEach(function (it) { it.row.classList.remove("pending"); });
    Object.keys(sel[t]).forEach(function (id) { if (!failed[id]) delete sel[t][id]; });
    bar.querySelectorAll("details.up").forEach(function (x) { x.open = false; });
    bar.querySelectorAll("input").forEach(function (i) { i.value = ""; });
    bar.querySelector("select[name=kind]").value = "";
    say(bar.querySelector(".msg"), e.detail.summary, 9000);
    syncSel();
  });

  if (bar) {
    bar.addEventListener("click", function (e) {
      if (e.target.closest("[data-do=clear]")) {
        sel = { todo: {}, entry: {} };
        syncSel();
      }
    });
  }
  if (toast) toast.addEventListener("click", function () { say(toast, ""); });

  // Answering an agent's questions: a box grows with what is typed, Enter sends
  // that question and Shift+Enter breaks the line. A refresh of the page must not
  // lose what is typed, so each box's text is kept by question and put back.
  var drafts = {};
  function grow(t) {
    t.style.height = "auto";
    t.style.height = Math.min(t.scrollHeight + 2, 160) + "px";
  }
  function restoreDrafts(root) {
    root.querySelectorAll(".qans textarea[data-qid]").forEach(function (t) {
      var d = drafts[t.dataset.qid];
      if (d && !t.value) t.value = d;
      grow(t);
    });
  }
  document.addEventListener("input", function (e) {
    var t = e.target;
    if (!t.matches || !t.matches(".qans textarea[data-qid]")) return;
    drafts[t.dataset.qid] = t.value;
    grow(t);
  });
  document.addEventListener("keydown", function (e) {
    var t = e.target;
    if (e.key !== "Enter" || e.shiftKey || e.isComposing || e.altKey || e.ctrlKey || e.metaKey || !t.matches || !t.matches(".qans textarea[data-qid]")) return;
    e.preventDefault();
    if (!t.value.trim()) return;
    var row = t.closest(".qa");
    var go = row.querySelector(t.dataset.mode === "send" ? "button[name=only]" : "button[data-copy-answers]");
    if (go) go.click();
  });
  document.addEventListener("htmx:afterRequest", function (e) {
    var d = e.detail;
    if (!d.successful || !d.elt.closest || !d.elt.closest("form.qans") || !d.requestConfig || !/\/answers$/.test(d.requestConfig.path || "")) return;
    var p = d.requestConfig.parameters || {};
    var one = p.only || p.use;
    d.elt.closest("form.qans").querySelectorAll("textarea[data-qid]").forEach(function (t) {
      if (one && t.dataset.qid !== String(one)) return;
      t.value = "";
      delete drafts[t.dataset.qid];
      grow(t);
    });
    // A box still holding text kept the page from refreshing; it is empty now.
    // The refresh the response asked for is throttled, so this one comes after it.
    setTimeout(function () { htmx.trigger(document.body, "iwork:changed"); }, 800);
  });
  // Without a window to type into, the answer is the message to paste.
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-copy-answers]");
    if (!b) return;
    var only = b.dataset.copyAnswers;
    var blocks = [];
    b.closest("form").querySelectorAll(".qa").forEach(function (row) {
      var t = row.querySelector("textarea[data-qid]");
      if (!t || !t.value.trim() || (only && t.dataset.qid !== only)) return;
      blocks.push("> " + row.dataset.q.replace(/\s+/g, " ").trim() + "\n" + t.value.trim());
    });
    if (!blocks.length) {
      say(toast, "Type an answer first.", 4000);
      return;
    }
    if (!navigator.clipboard) return;
    navigator.clipboard.writeText(blocks.join("\n\n")).then(function () {
      say(toast, "Copied. Paste it into the agent's session.", 5000);
    }).catch(function () {});
  });

  // Code reviews. A draft is saved as it is typed; until the server has it, a
  // refresh puts the typed text back. Boxes whose text goes nowhere until it is
  // sent (data-keep) are kept the same way.
  var saving = {};
  var typed = {};
  function saveDraft(t) {
    var text = t.value;
    clearTimeout(saving[t.id]);
    var p = new URLSearchParams({ text: text });
    if (t.dataset.pr) p.set("pr", t.dataset.pr);
    post(t.dataset.save, p).then(function (res) {
      if (res.ok) {
        if (unsaved[t.id] === text) delete unsaved[t.id];
      } else say(toast, "Your comment is not saved: " + (res.text || "try again."), 8000);
    });
  }
  document.addEventListener("input", function (e) {
    var t = e.target;
    if (t.matches && t.matches("[data-keep]")) typed[t.id] = t.value;
    if (!t.matches || !t.matches(".cr-draft")) return;
    unsaved[t.id] = t.value;
    clearTimeout(saving[t.id]);
    saving[t.id] = setTimeout(function () { saveDraft(t); }, 500);
  });
  document.addEventListener("focusout", function (e) {
    var t = e.target;
    if (t.matches && t.matches(".cr-draft") && t.id in unsaved) saveDraft(t);
    if (t.matches && t.matches(".cr input, .cr textarea, .cr select")) setTimeout(function () { htmx.trigger(document.body, "iwork:changed"); }, 900);
  });
  document.addEventListener("htmx:afterSettle", function () {
    [unsaved, typed].forEach(function (kept) {
      Object.keys(kept).forEach(function (id) {
        var t = document.getElementById(id);
        if (!t) delete kept[id];
        else if (t.value !== kept[id]) t.value = kept[id];
      });
    });
  });

  function reviewGo(id) {
    var t = document.getElementById(id);
    if (!t) return false;
    // At once: a refresh on the way would leave a smooth scroll short.
    t.scrollIntoView({ block: "start" });
    t.tabIndex = -1;
    t.focus({ preventScroll: true });
    t.classList.add("seen");
    setTimeout(function () { t.classList.remove("seen"); }, 1600);
    return true;
  }
  function lineForm(b) {
    var row = b.closest(".ln");
    var next = row.nextElementSibling;
    if (next && next.classList.contains("cr-inline")) {
      next.remove();
      return;
    }
    var fig = b.closest("[data-path]");
    var f = el("form", "cr-inline");
    var t = el("textarea");
    t.rows = 3;
    t.setAttribute("aria-label", "Your comment on line " + b.dataset.line);
    t.placeholder = "Your comment on " + fig.dataset.path + ":" + b.dataset.line;
    var acts = el("div", "cr-acts");
    var add = el("button", "mini", "Add to review");
    var no = el("button", "mini quiet", "Cancel");
    var err = el("span", "error");
    no.type = "button";
    no.addEventListener("click", function () { f.remove(); });
    acts.append(add, no, err);
    f.append(t, acts);
    f.addEventListener("submit", function (e) {
      e.preventDefault();
      e.stopPropagation();
      if (!t.value.trim()) return;
      add.disabled = true;
      var p = new URLSearchParams({ pr: fig.dataset.pr, head: fig.dataset.head, path: fig.dataset.path, line: b.dataset.line, text: t.value });
      if (b.dataset.old) {
        p.set("old", "1");
        p.set("path", fig.dataset.oldpath || fig.dataset.path);
      }
      post("/review/" + document.getElementById("cr").dataset.id + "/comment", p).then(function (res) {
        add.disabled = false;
        if (!res.ok) {
          err.textContent = res.text || "That did not work.";
          return;
        }
        f.remove();
        say(toast, "Added to your review.", 4000);
        htmx.trigger(document.body, "iwork:changed");
      });
    });
    row.after(f);
    t.focus();
  }
  document.addEventListener("click", function (e) {
    if (!e.target.closest) return;
    var g = e.target.closest("[data-go]");
    if (g) {
      e.preventDefault();
      e.stopPropagation();
      reviewGo(g.dataset.go);
      return;
    }
    var n = e.target.closest(".cr-code [data-line]");
    if (n) {
      lineForm(n);
      return;
    }
    var tb = e.target.closest(".cr-tbl");
    if (tb) {
      var on = !tb.classList.contains("on");
      document.querySelectorAll(".cr-tbl.on, .cr-er .hl").forEach(function (el) { el.classList.remove("on", "hl"); });
      var hit = null;
      if (on) {
        tb.classList.add("on");
        document.querySelectorAll(".cr-er rect[data-table]").forEach(function (r) {
          if (r.getAttribute("data-table") === tb.dataset.table) { r.classList.add("hl"); hit = hit || r; }
        });
      }
      if (hit) hit.scrollIntoView({ block: "center", behavior: "smooth" });
      return;
    }
    var a = e.target.closest("[data-askabout]");
    var box = document.getElementById("cr-askbox");
    if (a && box) {
      box.value = (box.value.trim() ? box.value.trim() + "\n" : "") + "About " + a.dataset.askabout + ": ";
      typed[box.id] = box.value;
      box.focus();
    }
  }, true);
  // The review master's conversation can be widened over the main column; the
  // choice is kept per browser.
  var wideKey = "iwork.review.wide";
  function placeWide() {
    var cr = document.getElementById("cr");
    var main = cr && cr.querySelector(".cr-main");
    if (!main) return;
    var r = main.getBoundingClientRect();
    cr.style.setProperty("--chat-left", r.left + "px");
    cr.style.setProperty("--chat-width", r.width + "px");
  }
  function setWide(on) {
    var cr = document.getElementById("cr");
    var b = document.getElementById("cr-widen");
    if (!cr) return;
    cr.classList.toggle("chat-wide", on);
    if (b) {
      b.setAttribute("aria-pressed", on ? "true" : "false");
      b.textContent = on ? "Narrow" : "Widen";
    }
    if (on) placeWide();
    try { localStorage.setItem(wideKey, on ? "1" : ""); } catch (_) {}
  }
  function keepWide() {
    var on = false;
    try { on = localStorage.getItem(wideKey) === "1"; } catch (_) {}
    if (document.getElementById("cr")) setWide(on);
  }
  document.addEventListener("click", function (e) {
    if (e.target.closest && e.target.closest("#cr-widen")) setWide(!document.getElementById("cr").classList.contains("chat-wide"));
  });
  document.addEventListener("keydown", function (e) {
    var cr = document.getElementById("cr");
    if (e.key === "Escape" && cr && cr.classList.contains("chat-wide")) setWide(false);
  });
  window.addEventListener("resize", placeWide);
  // Talking to the master folds the findings away, so the conversation has the
  // column's height; their heading opens them again, and the choice is kept.
  document.addEventListener("focusin", function (e) {
    if (e.target.id !== "cr-askbox") return;
    var d = document.getElementById("cr-findings");
    if (!d || !d.open) return;
    d.open = false;
    folded[fk(d)] = false;
    navState["f:" + d.id] = false;
    navSave();
  });
  document.addEventListener("htmx:afterSettle", keepWide);
  keepWide();
  // The conversation follows its newest line unless the reader scrolled up.
  var chatEnd = true;
  document.addEventListener("htmx:beforeSwap", function (e) {
    var t = e.detail.target;
    if (t && t.id === "cr-chat") chatEnd = t.scrollHeight - t.scrollTop - t.clientHeight < 40 || (e.detail.requestConfig || {}).verb === "post";
  });
  document.addEventListener("htmx:afterSwap", function (e) {
    var t = e.detail.target;
    if (t && t.id === "cr-chat" && chatEnd) t.scrollTop = t.scrollHeight;
  });
  // A changed file's diff is fetched the first time it is opened.
  document.addEventListener("toggle", function (e) {
    var d = e.target;
    if (!d.matches || !d.matches("details.cr-file") || !d.open) return;
    var box = d.querySelector(".cr-hunks");
    if (box.dataset.loaded) return;
    box.dataset.loaded = "1";
    fetch(d.dataset.src, { credentials: "same-origin" }).then(function (r) {
      if (!r.ok) throw new Error();
      return r.text();
    }).then(function (html) { box.innerHTML = html; }).catch(function () {
      delete box.dataset.loaded;
      box.textContent = "Could not load it. Close it and open it again.";
    });
  }, true);
  document.addEventListener("htmx:beforeRequest", function (e) {
    var f = e.detail.elt;
    if (!f.matches || !f.matches(".cr-send")) return;
    var left = Array.prototype.find.call(document.querySelectorAll(".cr-inline textarea, .cr-general textarea"), function (t) { return t.value.trim(); });
    if (!left) return;
    e.preventDefault();
    say(toast, "You wrote a comment that is not in the review yet. Add it or clear it first.", 8000);
    var d = left.closest("details");
    if (d) d.open = true;
    left.scrollIntoView({ block: "center" });
    left.focus();
  });
  document.addEventListener("htmx:afterRequest", function (e) {
    var d = e.detail;
    if (!d.requestConfig || d.requestConfig.verb !== "post" || !d.elt.closest || !d.elt.closest(".cr, .plan, table.repos")) return;
    if (d.successful) {
      if (d.elt.matches("form[data-reset]")) d.elt.querySelectorAll("[data-keep]").forEach(function (t) { delete typed[t.id]; });
      return;
    }
    // A tick or a small button has no room for the reason.
    if (d.elt.matches("input[type=checkbox]")) d.elt.checked = !d.elt.checked;
    if (d.elt.matches("input, button")) say(toast, d.xhr.status ? d.xhr.responseText.trim() || "That did not work." : "Could not reach the server.", 8000);
  });
  document.addEventListener("keydown", function (e) {
    if (e.target.id !== "cr-askbox" || e.key !== "Enter" || e.shiftKey || e.isComposing) return;
    e.preventDefault();
    if (e.target.value.trim()) e.target.form.requestSubmit();
  });
  document.addEventListener("iwork:go", function (e) { go(e.detail.url); });

  // Ticking pull requests on their page offers one review of them all.
  var prPicks = {};
  var prBar = null;
  function showPRBar() {
    var refs = Object.keys(prPicks);
    if (!refs.length) {
      if (prBar) prBar.remove();
      prBar = null;
      return;
    }
    if (!prBar) {
      prBar = el("div", "selbar");
      prBar.setAttribute("role", "region");
      prBar.setAttribute("aria-label", "Pull requests to review");
      prBar.append(el("span", "n"), el("button", "mini", ""), el("button", "mini quiet", "clear"), el("span", "msg"));
      prBar.children[1].addEventListener("click", function () {
        var btn = prBar.children[1];
        btn.disabled = true;
        fetch("/review", { method: "POST", credentials: "same-origin", headers: { "X-Iwork-Fetch": "1" }, body: new URLSearchParams({ pr: Object.keys(prPicks).join(" ") }) }).then(function (r) {
          var to = r.headers.get("HX-Trigger");
          return r.text().then(function (text) {
            btn.disabled = false;
            if (!r.ok) {
              if (prBar) prBar.children[3].textContent = text.trim() || "That did not work.";
              return;
            }
            prPicks = {};
            showPRBar();
            go(JSON.parse(to)["iwork:go"].url);
          });
        }).catch(function () {
          btn.disabled = false;
          if (prBar) prBar.children[3].textContent = "Could not reach the server.";
        });
      });
      prBar.children[2].addEventListener("click", function () {
        prPicks = {};
        syncPRs();
      });
      document.body.appendChild(prBar);
    }
    prBar.children[0].textContent = refs.length + " selected";
    prBar.children[1].textContent = refs.length === 1 ? "Review it" : "Review these " + refs.length + " together";
  }
  function syncPRs() {
    var present = {};
    document.querySelectorAll("input.prsel").forEach(function (b) {
      present[b.value] = true;
      b.checked = !!prPicks[b.value];
    });
    Object.keys(prPicks).forEach(function (k) { if (!present[k]) delete prPicks[k]; });
    showPRBar();
  }
  document.addEventListener("change", function (e) {
    var b = e.target;
    if (!b.matches || !b.matches("input.prsel")) return;
    if (b.checked) prPicks[b.value] = true;
    else delete prPicks[b.value];
    syncPRs();
  });
  document.addEventListener("htmx:afterSettle", syncPRs);

  // The sidebar: which projects are open is kept per browser. The page's own
  // project opens by itself unless it was closed on this page.
  var navKey = "iwork.nav";
  var navState = {};
  try { navState = JSON.parse(localStorage.getItem(navKey)) || {}; } catch (_) { navState = {}; }
  var navTouched = {};

  function navSave() {
    try { localStorage.setItem(navKey, JSON.stringify(navState)); } catch (_) {}
  }

  function applyNav(root) {
    root.querySelectorAll(".np-item[data-p]").forEach(function (el) {
      var id = el.dataset.p;
      var open = el.hasAttribute("data-cur") && !navTouched[id] ? true : !!navState[id];
      el.classList.toggle("open", open);
      var c = el.querySelector(".caret[aria-expanded]");
      if (c) c.setAttribute("aria-expanded", open ? "true" : "false");
    });
    root.querySelectorAll("details.fold[id]").forEach(function (d) {
      var k = "f:" + d.id;
      if (!(fk(d) in folded) && k in navState && !d.querySelector(".on")) d.open = navState[k];
    });
  }

  document.addEventListener("click", function (e) {
    var c = e.target.closest && e.target.closest(".np-item .caret[aria-expanded]");
    if (!c) return;
    var item = c.closest(".np-item");
    navState[item.dataset.p] = !item.classList.contains("open");
    navTouched[item.dataset.p] = true;
    navSave();
    applyNav(item.parentNode);
  });

  // Only the reader's own click is remembered: a fold also opens by itself.
  document.addEventListener("click", function (e) {
    var sum = e.target.closest && e.target.closest("details.fold[id] > summary");
    if (!sum) return;
    navState["f:" + sum.parentNode.id] = !sum.parentNode.open;
    navSave();
  });

  var menu = document.getElementById("menu");
  function setMenu(open) {
    document.body.classList.toggle("nav-open", open);
    if (menu) menu.setAttribute("aria-expanded", open ? "true" : "false");
  }
  if (menu) menu.addEventListener("click", function () { setMenu(!document.body.classList.contains("nav-open")); });

  // The cancel beside an action's question puts the question away again.
  document.addEventListener("click", function (e) {
    var c = e.target.closest && e.target.closest(".pc-cancel");
    if (!c) return;
    var d = c.closest("details.pc");
    if (d) {
      d.open = false;
      folded[fk(d)] = false;
    }
  });

  // Popups close when the reader clicks elsewhere.
  document.addEventListener("click", function (e) {
    document.querySelectorAll("details.sibmenu[open], details.np[open]").forEach(function (d) {
      if (!d.contains(e.target)) d.open = false;
    });
    var side = document.getElementById("side");
    if (document.body.classList.contains("nav-open") && menu && !menu.contains(e.target) && side && !side.contains(e.target)) setMenu(false);
  });

  // Now's counters filter its inbox; the choice survives the live refreshes.
  var inboxFilter = "";
  function applyFilter() {
    var box = document.getElementById("inbox");
    if (!box) return;
    var any = false;
    box.querySelectorAll(".ib-row").forEach(function (r) {
      var on = !inboxFilter || r.dataset.f === inboxFilter;
      r.hidden = !on;
      if (on) any = true;
    });
    box.querySelectorAll(".ib-g").forEach(function (g) { g.hidden = !g.querySelector(".ib-row:not([hidden])"); });
    var none = box.querySelector(".ib-none");
    if (none) none.hidden = any || !inboxFilter;
    document.querySelectorAll("#counters [data-f]").forEach(function (b) {
      b.setAttribute("aria-pressed", b.dataset.f === inboxFilter ? "true" : "false");
    });
  }
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("#counters [data-f]");
    if (!b) return;
    inboxFilter = inboxFilter === b.dataset.f ? "" : b.dataset.f;
    if (inboxFilter === "decide") {
      var d = document.getElementById("decisions-waiting");
      if (d) {
        d.open = true;
        folded[fk(d)] = true;
      }
    }
    applyFilter();
  });

  // A plan's tabs: the open one is in the address (#steps), so a link or a
  // reload lands on it, and the live refresh, which redraws every pane, keeps
  // it. A link into a tab (#step-4) opens the tab and that row.
  function planTabs(scroll) {
    var bar = document.getElementById("plan-tabs");
    if (!bar) return;
    var h = location.hash.slice(1);
    try { h = decodeURIComponent(h); } catch (e) { h = ""; }
    var tab = h && bar.querySelector('[role=tab][data-tab="' + CSS.escape(h) + '"]') ? h : "";
    var at = !tab && h ? document.getElementById(h) : null;
    var pane = at && at.closest(".tabpane");
    tab = tab || (pane ? pane.id.replace(/^pane-/, "") : "overview");
    bar.querySelectorAll("[role=tab]").forEach(function (t) { t.setAttribute("aria-selected", t.dataset.tab === tab ? "true" : "false"); });
    document.querySelectorAll(".plan .tabpane").forEach(function (p) { p.hidden = p.id !== "pane-" + tab; });
    if (scroll && at) {
      if (at.tagName === "DETAILS") {
        at.open = true;
        folded[fk(at)] = true;
      }
      at.scrollIntoView({ block: "start" });
    }
  }
  document.addEventListener("click", function (e) {
    var t = e.target.closest && e.target.closest("#plan-tabs [role=tab]");
    if (!t) return;
    history.replaceState(history.state, "", location.pathname + location.search + "#" + t.dataset.tab);
    planTabs(false);
  });
  window.addEventListener("hashchange", function () { planTabs(true); });
  document.addEventListener("htmx:afterSwap", function () { planTabs(false); });

  var feedTab = null;
  function applyTab() {
    var f = document.getElementById("feed");
    if (!f || !feedTab) return;
    f.querySelectorAll("[role=tab]").forEach(function (t) { t.setAttribute("aria-selected", t.dataset.tab === feedTab ? "true" : "false"); });
    f.querySelectorAll(".tabpane").forEach(function (p) { p.hidden = p.id !== "pane-" + feedTab; });
  }
  document.addEventListener("click", function (e) {
    var t = e.target.closest && e.target.closest("#feed [role=tab]");
    if (!t) return;
    feedTab = t.dataset.tab;
    applyTab();
  });

  // The switcher (Cmd-K): what the server finds for the typed text, walked
  // with the arrow keys.
  var sw = document.getElementById("switcher");
  var swq = document.getElementById("sw-q");
  var swl = document.getElementById("sw-list");
  var swItems = [];
  var swAt = 0;
  var swSeq = 0;
  var swTimer = null;
  var swNames = { page: "Pages", project: "Projects", task: "Tasks", pr: "Pull requests", todo: "Todos" };

  function swOpen() {
    sw.hidden = false;
    swq.value = "";
    swItems = [];
    swRender();
    swFetch();
    swq.focus();
  }
  function swClose() {
    sw.hidden = true;
  }
  function swFetch() {
    var seq = ++swSeq;
    var q = swq.value.trim();
    fetch("/api/switch?q=" + encodeURIComponent(q), { credentials: "same-origin" })
      .then(function (r) { return r.json(); })
      .then(function (d) {
        if (seq !== swSeq) return;
        swItems = d.items || [];
        if (q) {
          var matched = swItems.length > 0;
          swItems.push({ kind: "search", label: "Search everything for “" + q + "”", url: "/search?q=" + encodeURIComponent(q) });
          var it = { kind: "ask", label: "Ask iwork: " + q, ask: q, sub: navigator.platform.indexOf("Mac") === 0 ? "⌘↵" : "Ctrl+↵" };
          if (matched) swItems.push(it);
          else swItems.unshift(it);
        }
        swAt = 0;
        swRender();
      })
      .catch(function () {});
  }
  function el(tag, cls, text) {
    var x = document.createElement(tag);
    if (cls) x.className = cls;
    if (text) x.textContent = text;
    return x;
  }
  function swRender() {
    swl.textContent = "";
    var last = "";
    swItems.forEach(function (it, i) {
      if (it.kind !== last && swNames[it.kind]) {
        var h = el("li", "sw-h", swNames[it.kind]);
        h.setAttribute("role", "presentation");
        swl.appendChild(h);
      }
      last = it.kind;
      var li = el("li", "sw-i");
      li.id = "sw-" + i;
      li.dataset.i = i;
      li.setAttribute("role", "option");
      li.setAttribute("aria-selected", i === swAt ? "true" : "false");
      if (it.kind === "project" || it.kind === "task") li.appendChild(el("span", "dot d-" + (it.state || "none")));
      if (it.kind === "ask") li.classList.add("sw-ask");
      li.appendChild(el("span", "l", it.label));
      if (it.needs) li.appendChild(el("span", "nb", String(it.needs)));
      if (it.sub) li.appendChild(el("span", "s", it.sub));
      swl.appendChild(li);
    });
    if (!swItems.length && swq.value.trim()) swl.appendChild(el("li", "sw-h", "Nothing matches."));
    if (swItems.length) swq.setAttribute("aria-activedescendant", "sw-" + swAt);
    else swq.removeAttribute("aria-activedescendant");
    var cur = document.getElementById("sw-" + swAt);
    if (cur) cur.scrollIntoView({ block: "nearest" });
  }
  function swGo(i) {
    var it = swItems[i];
    if (!it) return;
    swClose();
    if (it.ask) ask(it.ask);
    else if (it.external) window.open(it.url, "_blank", "noopener");
    else go(it.url);
  }
  if (sw) {
    document.getElementById("jump").addEventListener("click", swOpen);
    swq.addEventListener("input", function () {
      clearTimeout(swTimer);
      swTimer = setTimeout(swFetch, 90);
    });
    swq.addEventListener("keydown", function (e) {
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        if (!swItems.length) return;
        swAt = (swAt + (e.key === "ArrowDown" ? 1 : swItems.length - 1)) % swItems.length;
        swRender();
      } else if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && swq.value.trim()) {
        e.preventDefault();
        swClose();
        ask(swq.value.trim());
      } else if (e.key === "Enter") {
        e.preventDefault();
        swGo(swAt);
      } else if (e.key === "Escape") {
        e.preventDefault();
        swClose();
      }
    });
    swl.addEventListener("click", function (e) {
      var li = e.target.closest(".sw-i");
      if (li) swGo(+li.dataset.i);
    });
    sw.addEventListener("click", function (e) { if (e.target === sw) swClose(); });
  }

  // Keys: Cmd-K or Ctrl-K switch, Cmd-J (Ctrl-J off a Mac) the drawer, N next
  // waiting, G then P the project. Only the drawer's own box lets Cmd-J
  // through while typing.
  var gAt = 0;
  var typedAt = 0;
  var mac = /Mac|iPhone|iPad|iPod/.test(navigator.platform || navigator.userAgent);
  document.addEventListener("keydown", function (e) {
    if ((mac ? e.metaKey : e.ctrlKey) && !e.altKey && !e.shiftKey && (e.key === "j" || e.key === "J")) {
      var t0 = e.target;
      if (sw && !sw.hidden) return;
      if (t0 && t0.id !== "as-q" && (t0.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t0.tagName))) return;
      e.preventDefault();
      drawerToggle();
      return;
    }
    if (sw && (e.metaKey || e.ctrlKey) && !e.altKey && !e.shiftKey && (e.key === "k" || e.key === "K")) {
      e.preventDefault();
      if (sw.hidden) swOpen();
      else swClose();
      return;
    }
    if (e.key === "Escape") {
      document.querySelectorAll("details.sibmenu[open], details.np[open]").forEach(function (d) { d.open = false; });
      setMenu(false);
      if (!e.defaultPrevented && drawer.classList.contains("on")) {
        if (asHist.hidden) drawerClose();
        else asHist.hidden = true;
      }
      return;
    }
    var t = e.target;
    if (t && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName))) {
      typedAt = Date.now();
      return;
    }
    if (e.metaKey || e.ctrlKey || e.altKey || e.defaultPrevented || (sw && !sw.hidden)) return;
    // A refresh can take the focus from a box mid-word: the next letters are
    // still typing, not shortcuts, and n once sent a message to another session.
    if (Date.now() - typedAt < 1000) {
      typedAt = Date.now();
      return;
    }
    var k = (e.key || "").toLowerCase();
    if (k === "g") {
      gAt = Date.now();
    } else if (k === "p" && Date.now() - gAt < 1500) {
      gAt = 0;
      if (here().project) go("/p/" + here().project);
    } else if (k === "n") {
      var next = document.getElementById("next-waiting");
      go(next ? next.getAttribute("href") : "/next?from=" + encodeURIComponent(here().here || location.pathname));
    }
  });

  // Notifications: each browser is turned on by itself, and remembers the last
  // notice it showed. The lock makes its tabs take turns, so one shows each.
  var noteKey = "iwork.notify", noteLast = "iwork.notify.last";
  function stored(k) { try { return localStorage.getItem(k); } catch (_) { return null; } }
  function store(k, v) { try { localStorage.setItem(k, v); } catch (_) {} }
  function notifying() {
    return "Notification" in window && Notification.permission === "granted" && stored(noteKey) === "on";
  }
  function notify(title, opts, click) {
    var n;
    // Some browsers, such as Chrome on Android, have it and refuse to make one.
    try { n = new Notification(title, opts); } catch (_) { return false; }
    n.onclick = function () { n.close(); click(); };
    return true;
  }
  function fetchNotices() {
    var last = stored(noteLast);
    return fetch("/notices" + (last === null ? "" : "?after=" + encodeURIComponent(last))).then(function (r) {
      if (!r.ok) throw new Error(r.status);
      return r.json();
    }).then(function (d) {
      store(noteLast, d.last);
      if (!notifying()) return;
      if (d.notices.length > 4) {
        notify(d.notices.length + " updates on pull requests", { body: d.notices.map(function (n) { return n.title; }).join("\n"), tag: "iwork-" + d.last, requireInteraction: d.stay },
          function () { window.focus(); go("/prs"); });
        return;
      }
      d.notices.forEach(function (n) {
        notify(n.title, { body: n.body, tag: "iwork-" + n.id, requireInteraction: d.stay }, function () { window.open(n.url, "_blank", "noopener"); });
      });
    }).catch(function () {}); // the next event or reconnect asks again
  }
  function checkNotices() {
    if (!notifying()) return;
    if (navigator.locks) navigator.locks.request("iwork-notices", fetchNotices);
    else fetchNotices();
  }
  function drawNotify() {
    var row = document.getElementById("notify-here");
    if (!row) return;
    var on = notifying(), can = "Notification" in window && window.isSecureContext, denied = can && Notification.permission === "denied";
    row.querySelector('[data-notify="on"]').hidden = on || !can || denied;
    row.querySelector('[data-notify="off"]').hidden = row.querySelector('[data-notify="test"]').hidden = !on;
    row.querySelector("[data-notify-state]").textContent = on ? "on" : !can ? "This browser cannot show them for this address." :
      denied ? "Blocked: allow notifications for this address in the browser's site settings, then reload." : "off";
  }
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-notify]");
    if (!b) return;
    if (b.dataset.notify === "test") {
      var sent = notify("Notifications from iwork work", { body: "This is the test you asked for.", tag: "iwork-test" }, function () { window.focus(); });
      say(toast, !sent ? "This browser refuses to show notifications from a page." : "Sent. If nothing shows, allow notifications for this browser in your system's settings, and check Do Not Disturb.", 9000);
    } else if (b.dataset.notify === "off") {
      store(noteKey, "off");
      drawNotify();
    } else {
      Notification.requestPermission().then(function (p) {
        if (p === "granted") {
          // Start from now, not from when it was last on.
          try { localStorage.removeItem(noteLast); } catch (_) {}
          store(noteKey, "on");
          checkNotices();
        }
        drawNotify();
      });
    }
  });
  document.addEventListener("htmx:afterSettle", drawNotify);
  drawNotify();

  connect();
})();

// A page swapped in by a boosted link keeps the stylesheet and script it was
// opened with; once the server runs a newer build, the next response reloads
// the page so it never draws new markup with old styles.
(function () {
  var meta = document.querySelector('meta[name="iwork-asset"]');
  if (!meta) return;
  var mine = meta.getAttribute("content");
  document.addEventListener("htmx:afterRequest", function (e) {
    var x = e.detail && e.detail.xhr;
    var theirs = x && x.getResponseHeader && x.getResponseHeader("X-Iwork-Asset");
    if (theirs && theirs !== mine) location.reload();
  });
})();

// Diagrams: a markdown block fenced as mermaid is drawn in place, in the
// panel's light or dark. A page that has one loads mermaid with it; one that
// arrives by a swap or a refresh loads it here. A drawn block keeps its
// source, so a refresh that brings the same source leaves the drawing be.
(function () {
  var dark = window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)");
  var waiting = null;
  var seq = 0;
  // Keyed by source: a refresh morphs the block back to fresh markup.
  var failed = new Set();
  function load(then) {
    if (window.mermaid) return then();
    if (!waiting) {
      waiting = [];
      var s = document.createElement("script");
      var asset = document.querySelector('meta[name="iwork-asset"]');
      s.src = "/static/mermaid.tiny.js" + (asset ? "?v=" + asset.content : "");
      s.onload = function () {
        var q = waiting;
        waiting = null;
        q.forEach(function (f) { f(); });
      };
      // Left unset, a failed load would hold every later draw in the queue.
      s.onerror = function () {
        waiting = null;
        s.remove();
        console.warn("iwork: could not load " + s.src + "; diagrams stay as text");
      };
      document.head.appendChild(s);
    }
    waiting.push(then);
  }
  function draw() {
    var codes = Array.prototype.filter.call(document.querySelectorAll("pre > code.language-mermaid"), function (code) {
      return !failed.has(code.textContent);
    });
    if (!codes.length) return;
    load(function () {
      mermaid.initialize({ startOnLoad: false, securityLevel: "strict", theme: dark && dark.matches ? "dark" : "default" });
      codes.forEach(function (code) {
        var pre = code.parentNode;
        var src = code.textContent;
        var id = "mermaid-" + ++seq;
        mermaid.render(id, src).then(function (r) {
          if (code.parentNode !== pre || !pre.isConnected) return;
          pre.dataset.mermaid = src;
          pre.classList.add("mermaid-drawn");
          pre.innerHTML = r.svg;
        }).catch(function (err) {
          failed.add(src);
          console.warn("iwork: a diagram could not be drawn", err);
          var left = document.getElementById("d" + id);
          if (left) left.remove();
        });
      });
    });
  }
  // A change of theme draws every diagram again from its source.
  if (dark) dark.addEventListener("change", function () {
    document.querySelectorAll("pre[data-mermaid]").forEach(function (pre) {
      var code = document.createElement("code");
      code.className = "language-mermaid";
      code.textContent = pre.dataset.mermaid;
      pre.replaceChildren(code);
      pre.classList.remove("mermaid-drawn");
      delete pre.dataset.mermaid;
    });
    draw();
  });
  if (document.readyState === "complete") draw();
  else document.addEventListener("DOMContentLoaded", draw);
  document.addEventListener("htmx:afterSettle", draw);
})();

// A template's companions: add, remove and reorder rows in place; the
// positions the server orders them by follow the rows.
(function () {
  function renumber(tb) {
    var rows = tb.querySelectorAll("tr.member");
    rows.forEach(function (tr, i) { tr.querySelector('input[name="member_pos"]').value = i + 1; });
    var none = document.getElementById("members-none");
    if (none) none.hidden = rows.length > 0;
  }
  document.addEventListener("click", function (e) {
    var t = e.target;
    if (t.id === "member-add") {
      var tpl = document.getElementById("member-new");
      var tb = document.querySelector("#members tbody");
      if (!tpl || !tb) return;
      tb.appendChild(tpl.content.firstElementChild.cloneNode(true));
      renumber(tb);
      return;
    }
    var row = t.closest && t.closest("#members tr.member");
    if (!row) return;
    var body = row.parentNode;
    if (t.hasAttribute("data-remove")) row.remove();
    else if (t.getAttribute("data-move") === "-1" && row.previousElementSibling) body.insertBefore(row, row.previousElementSibling);
    else if (t.getAttribute("data-move") === "1" && row.nextElementSibling) body.insertBefore(row.nextElementSibling, row);
    else return;
    renumber(body);
  });
})();

// A session's message box: Enter sends, Shift+Enter is a new line; a sent
// message clears the box and the conversation is read again to show it.
(function () {
  document.addEventListener("keydown", function (e) {
    var t = e.target;
    if (!t.closest || !t.closest("form.msgbox") || t.tagName !== "TEXTAREA" || e.key !== "Enter" || e.shiftKey || e.isComposing) return;
    e.preventDefault();
    if ((t.value.trim() || t.form.querySelector('input[name="file"]')) && t.form.requestSubmit) t.form.requestSubmit();
  });
  document.addEventListener("input", function (e) {
    var t = e.target;
    if (!t.closest || !t.closest("form.msgbox") || t.tagName !== "TEXTAREA") return;
    t.style.height = "auto";
    t.style.height = Math.min(t.scrollHeight, 200) + "px";
  });
  document.addEventListener("htmx:afterRequest", function (e) {
    var f = e.detail && e.detail.elt;
    if (!f || !f.matches || !f.matches("form.msgbox") || !e.detail.successful) return;
    var t = f.querySelector("textarea");
    t.value = "";
    t.style.height = "";
    var files = f.querySelector(".msg-files");
    if (files) files.innerHTML = "";
  });

  // Files: chosen, pasted or dropped. Each is kept by the server at once and
  // goes with the message as its path.
  function attach(form, list) {
    var box = form.querySelector(".msg-files");
    var action = form.getAttribute("action").replace(/\/message$/, "/upload");
    Array.prototype.forEach.call(list, function (file) {
      var chip = document.createElement("span");
      chip.className = "msg-file busy";
      chip.textContent = file.name || "pasted image";
      box.appendChild(chip);
      var data = new FormData();
      data.append("file", file, file.name || "pasted.png");
      fetch(action, { method: "POST", body: data, credentials: "same-origin" }).then(function (r) {
        if (!r.ok) return r.text().then(function (t) { throw new Error(t || r.statusText); });
        return r.json();
      }).then(function (j) {
        chip.className = "msg-file";
        chip.textContent = "";
        if (j.image) {
          var img = document.createElement("img");
          img.src = j.url;
          img.alt = j.name;
          chip.appendChild(img);
        } else {
          chip.appendChild(document.createTextNode(j.name));
        }
        var input = document.createElement("input");
        input.type = "hidden";
        input.name = "file";
        input.value = j.path;
        var x = document.createElement("button");
        x.type = "button";
        x.className = "msg-file-x";
        x.title = "Remove";
        x.textContent = "×";
        x.addEventListener("click", function () { chip.remove(); });
        chip.append(input, x);
      }).catch(function (err) {
        chip.className = "msg-file failed";
        chip.textContent = (file.name || "image") + ": " + err.message;
        setTimeout(function () { chip.remove(); }, 6000);
      });
    });
  }
  document.addEventListener("change", function (e) {
    var t = e.target;
    if (!t.matches || !t.matches("form.msgbox input.msg-pick")) return;
    attach(t.form, t.files);
    t.value = "";
  });
  document.addEventListener("paste", function (e) {
    var f = e.target.closest && e.target.closest("form.msgbox");
    var items = e.clipboardData && e.clipboardData.files;
    if (!f || !items || !items.length) return;
    e.preventDefault();
    attach(f, items);
  });
  document.addEventListener("dragover", function (e) {
    var f = e.target.closest && e.target.closest("form.msgbox");
    if (f && e.dataTransfer && Array.prototype.indexOf.call(e.dataTransfer.types, "Files") >= 0) {
      e.preventDefault();
      f.classList.add("drop");
    }
  });
  document.addEventListener("dragleave", function (e) {
    var f = e.target.closest && e.target.closest("form.msgbox");
    if (f && !f.contains(e.relatedTarget)) f.classList.remove("drop");
  });
  document.addEventListener("drop", function (e) {
    var f = e.target.closest && e.target.closest("form.msgbox");
    if (!f || !e.dataTransfer || !e.dataTransfer.files.length) return;
    e.preventDefault();
    f.classList.remove("drop");
    attach(f, e.dataTransfer.files);
  });
})();
