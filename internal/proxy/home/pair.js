// Nearhost's pair page: opened from the Home Screen, the page is already
// installed, so it asks for the code rather than saying to add it.
// iPadOS's Safari calls itself a Mac, so the name the core guessed from
// the user agent is "Mac": on a touch screen it is an iPad.
document.addEventListener("DOMContentLoaded", function () {
  var name = document.querySelector('input[name="name"]');
  if (name && name.value === "Mac" && navigator.maxTouchPoints > 1) name.value = "iPad";
  var standalone = window.matchMedia("(display-mode: standalone)").matches || window.navigator.standalone === true;
  if (!standalone) return;
  var inTab = document.getElementById("in-tab");
  var app = document.getElementById("standalone");
  if (app) {
    if (inTab) inTab.hidden = true;
    app.hidden = false;
  }
});
