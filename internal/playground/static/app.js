// The playground page. Text from the server is only ever set with
// textContent, never parsed as HTML, so an answer cannot inject markup.
"use strict";

const $ = (id) => document.getElementById(id);
const fmt = new Intl.NumberFormat("en");
const MAX = 500;

function untilReset(iso) {
  const ms = new Date(iso) - Date.now();
  if (!(ms > 0)) return "soon";
  const h = Math.floor(ms / 3600000);
  const m = Math.floor((ms % 3600000) / 60000);
  return h > 0 ? `${h} h ${m} min` : `${m} min`;
}

async function loadBudget() {
  try {
    const res = await fetch("/playground/budget", { cache: "no-store" });
    const b = await res.json();
    if (!res.ok) {
      $("numbers").textContent = b.error || "The budget is unavailable.";
      return;
    }
    const left = Math.max(0, b.remaining);
    const share = b.limit > 0 ? left / b.limit : 0;
    $("fill").style.width = `${(share * 100).toFixed(1)}%`;
    const meter = $("meter");
    meter.setAttribute("aria-valuemax", String(b.limit));
    meter.setAttribute("aria-valuenow", String(left));
    meter.classList.toggle("low", share < 0.1);
    let text = `${fmt.format(left)} of ${fmt.format(b.limit)} tokens left today`;
    if (b.reserved > 0) text += ` (${fmt.format(b.reserved)} held by calls running now)`;
    if (b.resetsAt) text += ` · refills in ${untilReset(b.resetsAt)}`;
    if (left === 0) text = `Used up for today · refills in ${b.resetsAt ? untilReset(b.resetsAt) : "a while"}`;
    $("numbers").textContent = text;
  } catch {
    $("numbers").textContent = "The budget could not be loaded.";
  }
}

function showStatus(text, isError) {
  const s = $("status");
  s.textContent = text;
  s.classList.toggle("error", Boolean(isError));
}

async function ask(event) {
  event.preventDefault();
  const question = $("question").value.trim();
  if (!question) return;
  $("send").disabled = true;
  $("answer").textContent = "";
  $("tokens").textContent = "";
  showStatus("Reserving tokens and asking the model…", false);
  try {
    const res = await fetch("/playground/ask", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ question }),
    });
    let data = {};
    try { data = await res.json(); } catch { /* not JSON: an error page in front of us */ }
    if (!res.ok) {
      const fallback = res.status === 429
        ? "Too many requests right now. Wait a moment and try again."
        : `Something went wrong (HTTP ${res.status}).`;
      showStatus(data.error || fallback, true);
    } else {
      showStatus(data.note || "", Boolean(data.note));
      $("answer").textContent = data.answer;
      $("tokens").textContent =
        `This call used ${fmt.format(data.inputTokens)} input + ${fmt.format(data.outputTokens)} output tokens.`;
    }
  } catch {
    showStatus("The playground could not be reached. Check your connection.", true);
  } finally {
    $("send").disabled = false;
    loadBudget();
  }
}

function count() {
  $("count").textContent = `${$("question").value.length} / ${MAX}`;
}

document.addEventListener("DOMContentLoaded", () => {
  $("ask").addEventListener("submit", ask);
  $("question").addEventListener("input", count);
  count();
  loadBudget();
  setInterval(() => { if (!document.hidden) loadBudget(); }, 60000);
});
