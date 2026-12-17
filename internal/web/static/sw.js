// XTwin Web Console Service Worker (security-conscious, network-only).
// Never caches /api/*, /auth/*, login ticket URLs, or any authenticated response.

const BYPASS_PREFIXES = [
  "/api/",
  "/auth/",
  "/console/login",
  "/act/",
  "/metrics",
  "/healthz",
];

const VALID_TABS = new Set([
  "inbox",
  "approvals",
  "chat",
  "tasks",
  "capabilities",
  "knowledge",
  "route",
  "usage",
  "reliability",
  "why",
  "doctor",
  "security",
  "audit",
]);

function shouldBypassRequest(request) {
  if (!request || request.method !== "GET") return true;
  let url;
  try {
    url = new URL(request.url);
  } catch (_) {
    return true;
  }
  if (url.origin !== self.location.origin) return true;
  if (url.searchParams.has("ticket")) return true;
  return BYPASS_PREFIXES.some(
    (prefix) => url.pathname === prefix || url.pathname.startsWith(prefix)
  );
}

function resolveTargetTab(data) {
  const raw =
    data && typeof data.tab === "string" ? data.tab.trim().toLowerCase() : "";
  return VALID_TABS.has(raw) ? raw : "approvals";
}

self.addEventListener("install", () => {
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  event.waitUntil(self.clients.claim());
});

self.addEventListener("fetch", (event) => {
  if (shouldBypassRequest(event.request)) {
    // Strictly network-only: never intercept or cache authenticated, API, or ticket routes.
    return;
  }
  // Network-only pass-through: do not persist responses into CacheStorage.
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const data = event.notification.data || {};
  const tab = resolveTargetTab(data);
  const targetId = typeof data.targetId === "string" ? data.targetId : "";
  const targetUrl = `/#${tab}`;

  event.waitUntil(
    self.clients
      .matchAll({ type: "window", includeUncontrolled: true })
      .then((clientList) => {
        const existing = clientList.find((client) => {
          try {
            return new URL(client.url).origin === self.location.origin;
          } catch (_) {
            return false;
          }
        });
        if (existing) {
          try {
            existing.postMessage({
              type: "xtwin:focus-tab",
              tab,
              targetId,
            });
          } catch (_) {
            // Ignore postMessage failures on closing clients.
          }
          if (typeof existing.focus === "function") {
            return existing.focus();
          }
          return undefined;
        }
        if (typeof self.clients.openWindow === "function") {
          return self.clients.openWindow(targetUrl);
        }
        return undefined;
      })
  );
});
