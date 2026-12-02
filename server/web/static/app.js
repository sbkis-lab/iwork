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

  // What the reader opened (a clamped row, a folded section) or ticked in the
  // work queue survives the live refreshes, which would otherwise reset it
  // every few seconds.
  var opened = {};
  var folded = {};
  var picked = {};

  function markLong(root) {
    root.querySelectorAll(".clamp").forEach(function (c) {
      if (opened[c.dataset.key]) c.classList.add("open");
      if (c.scrollHeight > c.clientHeight + 1 || c.classList.contains("open")) c.classList.add("long");
    });
    root.querySelectorAll("details[id]").forEach(function (d) {
      if (d.id in folded) d.open = folded[d.id];
    });
    root.querySelectorAll("input[type=checkbox][name=todo]").forEach(function (b) {
      if (b.value in picked) b.checked = picked[b.value];
    });
  }

  document.addEventListener("click", function (e) {
    if (e.target.closest && e.target.closest(".flash-x")) {
      e.target.closest(".flash").remove();
      return;
    }
    var c = e.target.closest && e.target.closest(".clamp.long");
    if (!c || e.target.closest("a, summary, button, form") || window.getSelection().toString()) return;
    c.classList.toggle("open");
    opened[c.dataset.key] = c.classList.contains("open");
  });

  document.addEventListener("toggle", function (e) {
    if (e.target.tagName === "DETAILS" && e.target.id) folded[e.target.id] = e.target.open;
  }, true);

  document.addEventListener("htmx:afterSettle", function (e) {
    var t = e.detail.elt;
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

  document.addEventListener("change", function (e) {
    var b = e.target;
    if (b.type === "checkbox" && b.name === "todo") picked[b.value] = b.checked;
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

  connect();
})();
