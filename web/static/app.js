// bambuctl: redraw on changes (SSE), confirmations, filament colours.
(function () {
  "use strict";

  function decorate(root) {
    root.querySelectorAll(".swatch[data-color]").forEach(function (el) {
      var c = el.getAttribute("data-color");
      if (/^[0-9A-Fa-f]{6}$/.test(c)) el.style.background = "#" + c;
    });
  }

  document.addEventListener("submit", function (e) {
    var msg = e.target.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) e.preventDefault();
  });

  document.addEventListener("DOMContentLoaded", function () {
    decorate(document);
    if (!document.body.hasAttribute("data-live") || !window.EventSource) return;
    var busy = false, again = false;
    function redraw() {
      if (busy) { again = true; return; }
      busy = true;
      fetch(location.href, { credentials: "same-origin" })
        .then(function (r) {
          if (r.redirected || !r.ok) throw new Error("reload");
          return r.text();
        })
        .then(function (html) {
          var next = new DOMParser().parseFromString(html, "text/html").querySelector("main");
          var main = document.querySelector("main");
          // Do not redraw under someone typing.
          if (next && main && !main.contains(document.activeElement && document.activeElement.tagName === "INPUT" ? document.activeElement : null)) {
            main.innerHTML = next.innerHTML;
            decorate(main);
          }
        })
        .catch(function () { location.reload(); })
        .finally(function () {
          busy = false;
          if (again) { again = false; redraw(); }
        });
    }
    new EventSource("/events").addEventListener("update", redraw);
  });
})();
