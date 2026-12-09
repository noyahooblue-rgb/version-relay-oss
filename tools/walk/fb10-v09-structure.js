// N9-17 / FB-10 Layer (a): Structural assertions for all 0.9 new pages.
// Designed to run alongside tools/walk/fb10-structure.js in headless Playwright/Node.
// Usage: node tools/walk/fb10-v09-structure.js --base http://127.0.0.1:8080

"use strict";

const V09_PAGE_SPECS = [
  {
    name: "home-latest-and-search",
    path: "/browse/",
    requiredSelectors: [
      "#vr-global-search",
      "#vr-global-search-results"
    ]
  },
  {
    name: "diff-overview",
    path: "/diff",
    authRequired: true,
    requiredSelectors: [
      "main",
      "#diff-compare-form",
      "#diff-files-body"
    ]
  },
  {
    name: "settings-access-policy",
    path: "/settings/access",
    authRequired: true,
    requiredSelectors: [
      "main",
      "form"
    ]
  },
  {
    name: "layer-oneclick-publish",
    path: "/browse/DEMO-PROJ/DEMO-BATCH/%E6%AD%A3%E5%BC%8F%E7%89%88%E6%9C%AC/",
    authRequired: true,
    requiredSelectors: [
      "#vr-oneclick-bar",
      "#btn-oneclick-publish",
      "#vr-pub-pill"
    ]
  }
];

if (typeof module !== "undefined" && module.exports) {
  module.exports = { V09_PAGE_SPECS };
}
