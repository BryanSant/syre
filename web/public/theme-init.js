// Applies the saved theme before the first paint, so a light-theme user never sees a dark
// flash. A plain, synchronous script from the app's own origin: the hub's
// Content-Security-Policy allows no inline script.
(function () {
  try {
    var p = localStorage.getItem('syre.theme');
    var dark = p === 'system' ? window.matchMedia('(prefers-color-scheme: dark)').matches : p !== 'light';
    var theme = dark ? 'dark' : 'light';
    var root = document.documentElement;
    root.dataset.theme = theme;
    root.classList.add(theme);
    root.style.colorScheme = theme;
    var m = document.querySelector('meta[name="theme-color"]');
    if (m) m.setAttribute('content', dark ? '#111214' : '#f5f6f8');
  } catch (e) {}
})();
