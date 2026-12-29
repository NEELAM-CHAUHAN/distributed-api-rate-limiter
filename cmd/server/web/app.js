const API = {
  8081: "http://localhost:8081",
  8082: "http://localhost:8082"
};

const $ = (id) => document.getElementById(id);
let alternateNext = "8081";
let requestCount = 0;

function setInstanceStatus(number, online, data = {}) {
  const pill = $(`status-${number}`);
  pill.textContent = online ? "ONLINE" : "OFFLINE";
  pill.className = `status-pill ${online ? "online" : "offline"}`;
  $(`instance-id-${number}`).textContent = data.instance_id || (online ? "unknown" : "unavailable");
  $(`redis-${number}`).textContent = data.status || (online ? "unknown" : "unreachable");
}

async function checkInstance(number, port) {
  try {
    const response = await fetch(`${API[port]}/health`, { cache: "no-store" });
    const data = await response.json();
    setInstanceStatus(number, response.ok && data.status === "ok", data);
    return response.ok && data.status === "ok";
  } catch {
    setInstanceStatus(number, false);
    return false;
  }
}

async function refreshHealth() {
  $("status-1").textContent = "CHECKING";
  $("status-1").className = "status-pill checking";
  $("status-2").textContent = "CHECKING";
  $("status-2").className = "status-pill checking";
  const states = await Promise.all([checkInstance(1, "8081"), checkInstance(2, "8082")]);
  const online = states.filter(Boolean).length;
  $("instance-count").innerHTML = `${online} <small>/ 2 online</small>`;
  $("instance-summary").textContent = online === 2 ? "Both API instances are healthy" : `${2 - online} instance(s) need attention`;
}

function selectedPort() {
  const selected = $("target-instance").value;
  if (selected === "alternate") {
    const current = alternateNext;
    alternateNext = alternateNext === "8081" ? "8082" : "8081";
    return current;
  }
  return selected;
}

function setResponse({ status, statusText, data, limit, remaining, retryAfter, degraded, duration, port, error }) {
  const success = status >= 200 && status < 300;
  const denied = status === 429;
  const responseStatus = $("response-status");
  const title = error ? "Connection error" : denied ? "Rate limit exceeded" : success ? "Request allowed" : "Request returned an error";
  const detail = error || (degraded ? "Allowed in fail-open mode; rate limiter backend is degraded." : `${statusText} · API Instance ${port === "8081" ? "1" : "2"} · ${duration} ms`);
  responseStatus.innerHTML = `<span class="response-symbol">${success ? "✓" : denied ? "!" : "×"}</span><div><strong>${title}</strong><p>${escapeHTML(detail)}</p></div>`;
  $("http-status").textContent = status ? `${status}` : "ERR";
  $("http-status").style.color = denied || error || status >= 500 ? "var(--red)" : "var(--green)";
  $("remaining").textContent = remaining ?? "—";
  $("rate-limit").textContent = limit ?? "—";
  $("retry-after").textContent = retryAfter ? `${retryAfter}s` : "—";
  const numericRemaining = Number(remaining);
  const hasRemaining = remaining !== null && remaining !== undefined && Number.isFinite(numericRemaining);
  $("token-label").textContent = hasRemaining ? `${numericRemaining} / ${limit || 5}` : "— / 5";
  $("token-fill").style.width = hasRemaining ? `${Math.max(0, Math.min(100, numericRemaining / Number(limit || 5) * 100))}%` : "0%";
  $("response-time").textContent = new Date().toLocaleTimeString();
  $("json-output").textContent = JSON.stringify(data || { error }, null, 2);
}

function escapeHTML(value) {
  return String(value).replace(/[&<>"']/g, (char) => ({
    "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"
  })[char]);
}

function addActivity({ allowed, endpoint, port, client, status, remaining }) {
  const body = $("activity-body");
  const empty = body.querySelector(".empty-row");
  if (empty) empty.remove();
  const row = document.createElement("tr");
  const resultClass = allowed ? "ok" : status === 429 ? "denied" : "error";
  const resultText = allowed ? "ALLOWED" : status === 429 ? "DENIED" : "ERROR";
  row.innerHTML = `
    <td><span class="result-tag ${resultClass}">${resultText}</span></td>
    <td>${escapeHTML(endpoint)}</td>
    <td>API ${port === "8081" ? "1" : "2"}</td>
    <td>${escapeHTML(client)}</td>
    <td><span class="status-code">${status || "ERR"}</span></td>
    <td>${remaining ?? "—"}</td>`;
  body.prepend(row);
  while (body.children.length > 12) body.lastElementChild.remove();
}

async function sendRequest({ silent = false } = {}) {
  const client = $("user-id").value.trim();
  if (!client) {
    alert("Enter a Client ID first.");
    $("user-id").focus();
    return;
  }
  const endpoint = $("endpoint").value;
  const port = selectedPort();
  const button = $("send-request");
  button.disabled = true;
  const started = performance.now();
  try {
    const response = await fetch(`${API[port]}${endpoint}`, {
      method: "GET",
      headers: { "X-User-ID": client },
      cache: "no-store"
    });
    const duration = Math.round(performance.now() - started);
    const text = await response.text();
    let data;
    try { data = JSON.parse(text); } catch { data = { raw: text }; }
    const limit = response.headers.get("X-RateLimit-Limit");
    const remaining = response.headers.get("X-RateLimit-Remaining");
    const retryAfter = response.headers.get("Retry-After");
    const degraded = response.headers.get("X-RateLimit-Status") === "degraded";
    const allowed = response.ok;
    setResponse({ status: response.status, statusText: response.statusText, data, limit, remaining, retryAfter, degraded, duration, port });
    addActivity({ allowed, endpoint, port, client, status: response.status, remaining });
    requestCount++;
    if (!silent && response.status === 429) $("response-status").scrollIntoView({ behavior: "smooth", block: "nearest" });
    return response.status;
  } catch (error) {
    const duration = Math.round(performance.now() - started);
    setResponse({ status: 0, data: null, duration, port, error: `${error.message}. Check that Docker Compose is running and both API ports are reachable.` });
    addActivity({ allowed: false, endpoint, port, client, status: "ERR", remaining: null });
    return 0;
  } finally {
    button.disabled = false;
  }
}

$("refresh-health").addEventListener("click", refreshHealth);
$("send-request").addEventListener("click", () => sendRequest());
$("burst-request").addEventListener("click", async () => {
  const button = $("burst-request");
  button.disabled = true;
  const oldText = button.textContent;
  button.textContent = "Sending burst…";
  $("target-instance").value = "alternate";
  for (let i = 0; i < 6; i++) {
    await sendRequest({ silent: true });
    await new Promise(resolve => setTimeout(resolve, 120));
  }
  button.disabled = false;
  button.textContent = oldText;
  refreshHealth();
});
$("clear-log").addEventListener("click", () => {
  $("activity-body").innerHTML = '<tr class="empty-row"><td colspan="6">No requests yet. Send a request to populate the activity log.</td></tr>';
});

refreshHealth();
setInterval(refreshHealth, 10000);
