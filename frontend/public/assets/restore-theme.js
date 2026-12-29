// Seed kit-ui's first paint with the latest choice across vaults and daemon restarts.
try {
  const saved = document.cookie.match(/(?:^|;\s*)docbank-theme=([^;]*)/)?.[1];
  if (saved === "light" || saved === "dark" || saved === "system") {
    localStorage.setItem("docbank-theme", saved);
  }
} catch {
  // Leave kit-ui to use its fallback when browser storage is blocked.
}
