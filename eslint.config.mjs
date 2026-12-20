// G-E: frontend static gate. Catches ReferenceError-class bugs (rc2: C/VR undefined).
export default [{ ignores: ["web/static/dist/**"] }, {
  files: ["web/static/**/*.js"],
  languageOptions: { ecmaVersion: 2022, sourceType: "script",
    globals: { window:"readonly", document:"readonly", console:"readonly", fetch:"readonly",
      localStorage:"readonly", sessionStorage:"readonly", location:"readonly", navigator:"readonly",
      setTimeout:"readonly", clearTimeout:"readonly", setInterval:"readonly", clearInterval:"readonly",
      URL:"readonly", URLSearchParams:"readonly", FormData:"readonly", Blob:"readonly", File:"readonly",
      FileReader:"readonly", XMLHttpRequest:"readonly", EventSource:"readonly", WebSocket:"readonly",
      MutationObserver:"readonly", IntersectionObserver:"readonly", ResizeObserver:"readonly",
      requestAnimationFrame:"readonly", cancelAnimationFrame:"readonly", getComputedStyle:"readonly",
      alert:"readonly", confirm:"readonly", prompt:"readonly", CSS:"readonly", CustomEvent:"readonly",
      Event:"readonly", HTMLElement:"readonly", Node:"readonly", crypto:"readonly", TextEncoder:"readonly",
      TextDecoder:"readonly", AbortController:"readonly", Headers:"readonly", Request:"readonly",
      Response:"readonly", DOMParser:"readonly", history:"readonly", atob:"readonly", btoa:"readonly", queueMicrotask:"readonly" } },
  rules: { "no-undef": "error", "no-unused-vars": ["error", { args: "none", caughtErrors: "none" }] }
}];
