// One event stream for the whole page. Every write on the server arrives as a
// 'change'; the page re-fetches its own main section (see layout.html), so
// what is shown is always rendered by the server, never patched here.
(function () {
  var live = document.getElementById("live");
  var project = document.body.dataset.project || "";
  var source;

  function connect() {
    source = new EventSource("/api/events");
    source.onopen = function () {
      live.textContent = "live";
      live.classList.add("on");
    };
    source.onerror = function () {
      live.textContent = "reconnecting";
      live.classList.remove("on");
    };
    source.addEventListener("change", function (e) {
      var ev = {};
      try { ev = JSON.parse(e.data); } catch (_) {}
      if (!project || !ev.project || ev.project === project) {
        htmx.trigger(document.body, "iwork:changed");
      }
    });
  }

  // Typing into a form must not be wiped by a refresh of the section it is in;
  // a hidden tab need not poll transcripts.
  document.addEventListener("htmx:beforeRequest", function (e) {
    var active = document.activeElement;
    if (e.detail.elt.id === "main" && active && /INPUT|TEXTAREA|SELECT/.test(active.tagName) && active.value) {
      e.preventDefault();
    }
    if (document.hidden && (e.detail.elt.classList.contains("tile-body") || e.detail.elt.id === "tools")) {
      e.preventDefault();
    }
  });

  // A transcript tile follows its newest lines unless the reader scrolled up
  // in it; that choice survives the tile's polling and the page's refreshes.
  var scrolled = {};
  document.addEventListener("scroll", function (e) {
    var t = e.target;
    if (!t.classList || !t.classList.contains("tile-body")) return;
    scrolled[t.id] = t.scrollTop + t.clientHeight < t.scrollHeight - 24 ? t.scrollTop : null;
  }, true);
  function pinTiles(root) {
    root.querySelectorAll(".tile-body").forEach(function (t) {
      var at = scrolled[t.id];
      t.scrollTop = at == null ? t.scrollHeight : at;
    });
  }

  // What the reader opened (a clamped row, a folded section) or ticked
  // survives the live refreshes, which would otherwise reset it every few
  // seconds.
  var opened = {};
  var folded = {};

  function markLong(root) {
    root.querySelectorAll(".clamp").forEach(function (c) {
      if (opened[c.dataset.key]) c.classList.add("open");
      if (c.scrollHeight > c.clientHeight + 1 || c.classList.contains("open")) c.classList.add("long");
    });
    root.querySelectorAll("details[id]").forEach(function (d) {
      if (d.id in folded) d.open = folded[d.id];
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
    if (e.target.tagName === "DETAILS" && e.target.id) folded[e.target.id] = e.target.open;
  }, true);

  // A refresh swaps the whole of #main; the page stays where the reader was.
  var keepY = null;
  document.addEventListener("htmx:beforeSwap", function (e) {
    if (e.detail.target && e.detail.target.id === "main") keepY = window.scrollY;
  });

  document.addEventListener("htmx:afterSettle", function (e) {
    var t = e.detail.elt;
    if (keepY !== null && t.id === "main") {
      if (window.scrollY !== keepY) window.scrollTo(0, keepY);
      keepY = null;
    }
    if (t.classList && t.classList.contains("tile-body")) {
      pinTiles(t.parentNode);
      return;
    }
    markLong(document);
    pinTiles(document);
  });
  document.addEventListener("DOMContentLoaded", function () {
    markLong(document);
    pinTiles(document);
    if (document.querySelector(".fullbody")) window.scrollTo(0, document.body.scrollHeight);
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
    return el.closest(".wg, details.decisions, .panel, table");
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

  document.addEventListener("change", function (e) {
    var a = e.target;
    if (!a.matches || !a.matches("input.selall")) return;
    listTicks(a).forEach(function (b) { setPick(b.dataset.t, b.value, a.checked); });
    picked();
  });

  // The page a request came from stays as it is: the live refresh redraws what
  // changed, and typing in a field would stop it, so focus is let go first.
  function refreshMain() {
    var a = document.activeElement;
    if (a && a !== document.body && a.blur) a.blur();
    var m = document.getElementById("main");
    if (m && m.hasAttribute("hx-get")) htmx.trigger(document.body, "iwork:changed");
    else location.reload();
  }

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

  // A row's own buttons post in the background and the page redraws in place;
  // without this script they post as forms and land back on the page.
  document.addEventListener("submit", function (e) {
    var f = e.target;
    var s = e.submitter;
    var action = (s && s.getAttribute("formaction") && s.formAction) || f.action;
    var method = (s && s.getAttribute("formmethod")) || f.method;
    var path = new URL(action, location.href).pathname;
    if (method.toLowerCase() !== "post" || !/^\/(todos|log)\/[^/]+\/[a-z-]+$/.test(path)) return;
    e.preventDefault();
    var params = new URLSearchParams(s && s.getAttribute("formaction") ? [] : new FormData(f));
    if (s && s.name && !s.getAttribute("formaction")) params.append(s.name, s.value);
    if (s) s.disabled = true;
    post(action, params).then(function (r) {
      if (s) s.disabled = false;
      if (!r.ok) {
        say(toast, r.text || "That did not work.", 8000);
        return;
      }
      var d = f.closest("details[id]");
      if (d) {
        d.open = false;
        folded[d.id] = false;
      }
      if (r.notice) say(toast, r.notice, 8000);
      refreshMain();
    });
  });

  function bulk(what) {
    var t = what === "revoke" ? "entry" : "todo";
    var ids = Object.keys(sel[t]);
    var p = new URLSearchParams();
    ids.forEach(function (id) { p.append(t, id); });
    if (what === "revoke") {
      var reason = bar.querySelector("[data-reason]").value.trim();
      if (!reason) {
        say(bar.querySelector(".msg"), "Say why they are revoked.", 6000);
        renderBar();
        return;
      }
      p.set("reason", reason);
    } else {
      p.set("action", what.action);
      if (what.kind) p.set("kind", what.kind);
      if (what.action === "gate") p.set("after", what.after);
    }
    post(t === "entry" ? "/log/bulk" : "/todos/bulk", p).then(function (r) {
      var msg = bar.querySelector(".msg");
      if (!r.ok) {
        say(msg, r.text || "That did not work.", 8000);
        renderBar();
        return;
      }
      var res = JSON.parse(r.text);
      var failed = {};
      res.failed.forEach(function (x) { failed[x.id] = true; });
      Object.keys(sel[t]).forEach(function (id) { if (!failed[id]) delete sel[t][id]; });
      bar.querySelectorAll("details.up").forEach(function (d) { d.open = false; });
      bar.querySelectorAll("input").forEach(function (i) { i.value = ""; });
      bar.querySelector("[data-kind]").value = "";
      say(msg, res.summary, 9000);
      syncSel();
      refreshMain();
    });
  }

  if (bar) {
    bar.addEventListener("click", function (e) {
      var b = e.target.closest("[data-do]");
      if (!b) return;
      var d = b.dataset.do;
      if (d === "clear") {
        sel = { todo: {}, entry: {} };
        syncSel();
      } else if (d === "revoke") {
        bulk("revoke");
      } else if (d === "gate") {
        var after = bar.querySelector("[data-after]").value.trim();
        if (!after) {
          say(bar.querySelector(".msg"), "Name what they wait for, or use no gate.", 6000);
          renderBar();
          return;
        }
        bulk({ action: "gate", after: after });
      } else if (d === "nogate") {
        bulk({ action: "gate", after: "" });
      } else {
        bulk({ action: d });
      }
    });
    bar.addEventListener("change", function (e) {
      if (e.target.matches("[data-kind]") && e.target.value) bulk({ action: "kind", kind: e.target.value });
    });
  }
  if (toast) toast.addEventListener("click", function () { say(toast, ""); });

  connect();
})();
