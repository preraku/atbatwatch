const isLocal = window.location.hostname === "localhost" || window.location.hostname === "127.0.0.1";
const API = isLocal
  ? "http://localhost:8000"
  : "https://api.atbatwatch.prerak.net";

function token() {
  return localStorage.getItem("token");
}

function setToken(t) {
  localStorage.setItem("token", t);
}

function clearToken() {
  localStorage.removeItem("token");
}

async function request(method, path, body, options = {}) {
  const headers = { "Content-Type": "application/json" };
  const t = token();
  if (t) headers["Authorization"] = "Bearer " + t;
  const res = await fetch(API + path, {
    method,
    headers,
    body: body ? JSON.stringify(body) : undefined,
    signal: options.signal,
  });
  if (res.status === 204) return null;

  const text = await res.text();
  let data = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = null;
    }
  }

  if (res.status === 401 && !path.startsWith("/auth/")) {
    clearToken();
    location.replace("login.html");
    throw new Error((data && data.detail) || "Session expired. Please log in again.");
  }

  if (!res.ok) {
    throw new Error((data && data.detail) || res.statusText || `HTTP ${res.status}`);
  }
  return data;
}

export { token, setToken, clearToken, request };
