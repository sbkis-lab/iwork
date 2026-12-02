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

  // Typing into a form must not be wiped by a refresh of the section it is in.
  document.addEventListener("htmx:beforeRequest", function (e) {
    var active = document.activeElement;
    if (e.detail.elt.id === "main" && active && /INPUT|TEXTAREA|SELECT/.test(active.tagName) && active.value) {
      e.preventDefault();
    }
  });

  connect();
})();
