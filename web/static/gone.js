"use strict";

const checkAgain = document.getElementById("check-again");
const statusURL = `/status/${encodeURIComponent(checkAgain.dataset.id)}`;
const checkEvery = 3000;
const stopAt = performance.now() + 10 * 60 * 1000;

// Reload the current URL so it keeps its fragment.
checkAgain.addEventListener("click", () => location.reload());

async function checkForDownload() {
  const remaining = stopAt - performance.now();
  if (remaining <= 0) {
    return;
  }

  const request = new AbortController();
  const timer = setTimeout(() => request.abort(), Math.min(remaining, checkEvery));
  try {
    const response = await fetch(statusURL, { signal: request.signal });
    if (response.ok) {
      const { state } = await response.json();
      if (typeof state === "string" && state !== "unknown") {
        location.reload();
        return;
      }
    }
  } catch {
    // Try again after a slow or interrupted response.
  } finally {
    clearTimeout(timer);
  }
  setTimeout(checkForDownload, checkEvery);
}

setTimeout(checkForDownload, checkEvery);
