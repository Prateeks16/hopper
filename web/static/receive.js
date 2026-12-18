"use strict";

// A double click would ask for the file twice: the second
// request makes the browser drop the first, and then finds the file already
// taken. So let the first click through and ignore the rest.
const button = document.getElementById("download");
let started = false;

button.addEventListener("click", (event) => {
  if (started) {
    event.preventDefault();
    return;
  }
  started = true;
  button.textContent = "Download started";
  button.classList.add("used");
});

// Coming back with the Back button can show this page as it was left. Load it
// again, so that it tells the truth about the link.
window.addEventListener("pageshow", (event) => {
  if (event.persisted) {
    location.reload();
  }
});
