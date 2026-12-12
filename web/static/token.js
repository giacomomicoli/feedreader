// Copies the token from the URL fragment (#token) of a setup or invite link
// into the form's token field, then drops the fragment from the address bar
// and the history entry. The fragment is never sent to the server, so the
// token stays out of request and proxy logs.
(function () {
  "use strict";
  var token = window.location.hash.slice(1);
  if (!token) return;
  history.replaceState(null, "", window.location.pathname + window.location.search);
  function fill() {
    var field = document.getElementById("auth-token");
    if (field && !field.value) field.value = decodeURIComponent(token);
  }
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", fill);
  else fill();
})();
