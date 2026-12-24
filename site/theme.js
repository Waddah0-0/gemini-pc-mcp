(function () {
  try {
    var saved = localStorage.getItem("gemini-pc-mcp-theme");
    if (saved === "light" || saved === "dark") {
      document.documentElement.setAttribute("data-theme", saved);
    }
  } catch (e) {}
})();
