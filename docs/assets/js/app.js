/** Custom scripts */

// Cmd+K / Ctrl+K focuses Doks FlexSearch input across homepage and /docs
document.addEventListener('keydown', (e) => {
  if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
    const search = document.getElementById('search');
    if (search) {
      e.preventDefault();
      search.focus();
    }
  }
});
