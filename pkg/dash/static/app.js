// Glue for the dashboard's live refresh. htmx polls the fragment URLs named
// in the markup; this file only changes three defaults.
(function () {
  "use strict";
  if (!window.htmx) return;

  // Swap error responses too. The server answers a failed store read with a
  // 5xx whose body is the error banner; without this htmx would keep showing
  // the last good data with no sign that it is stale.
  htmx.config.responseHandling = [
    { code: "204", swap: false },
    { code: "[23]..", swap: true },
    { code: "[45]..", swap: true, error: true },
  ];

  // Say so when the dashboard server itself cannot be reached.
  var lost = document.getElementById("conn-lost");
  document.body.addEventListener("htmx:sendError", function () { if (lost) lost.hidden = false; });
  document.body.addEventListener("htmx:timeout", function () { if (lost) lost.hidden = false; });
  document.body.addEventListener("htmx:afterOnLoad", function () { if (lost) lost.hidden = true; });

  // Keep <details> open across a refresh (the retired machines list).
  var open = [];
  document.body.addEventListener("htmx:beforeSwap", function (e) {
    open = Array.prototype.map.call(e.detail.target.querySelectorAll("details[id][open]"), function (d) { return d.id; });
  });
  document.body.addEventListener("htmx:afterSwap", function () {
    open.forEach(function (id) {
      var d = document.getElementById(id);
      if (d) d.open = true;
    });
  });
})();
