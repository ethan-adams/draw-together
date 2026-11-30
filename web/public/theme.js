// Set the saved theme before first paint so there's no flash. No saved value
// means follow the OS preference (handled in CSS). Loaded from index.html as a
// plain blocking script; it lives in its own file so the Content-Security-Policy
// does not need to allow inline scripts.
try {
  var t = localStorage.getItem('draw-theme');
  if (t === 'light' || t === 'dark') document.documentElement.dataset.theme = t;
} catch (e) {}
