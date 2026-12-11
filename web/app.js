// Give one, get one: the vending machine front end.
// Plain text only: everything a stranger wrote goes into the page with textContent.
(() => {
  "use strict";

  const $ = (id) => document.getElementById(id);
  const LOCAL = ["localhost", "127.0.0.1", "[::1]", ""].includes(location.hostname);
  const API_BASE = LOCAL ? "http://127.0.0.1:8080" : document.querySelector('meta[name="api-base"]').content;
  const API = API_BASE.replace(/\/+$/, "") + "/vending";

  const SLOTS = {
    song: { name: "Song", prompt: "An underrated song and when to play it. Track and artist." },
    quote: { name: "Quote", prompt: "A line you'd want a stranger to read today." },
    tip: { name: "Tip", prompt: "One honest lesson that took you too long to learn." },
    snack: { name: "Snack", prompt: "A weirdly good snack combo you swear by." },
    wildcard: { name: "Wildcard", prompt: "Anything worth passing on: a film, a habit, a tiny dare." },
  };
  const SONG_HOSTS = ["open.spotify.com", "spotify.link", "youtube.com", "www.youtube.com", "m.youtube.com",
    "music.youtube.com", "youtu.be", "music.apple.com"];
  const SEEN_KEY = "gogo:seen";
  const SOUND_KEY = "gogo:sound";
  const MIN = 10, MAX = 280;
  const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)");

  const form = $("swap-form"), bodyEl = $("body"), tagEl = $("tag"), trapEl = $("website");
  const countEl = $("body-count"), errorEl = $("form-error"), swapBtn = $("swap");
  const counterEl = $("counter"), soundBtn = $("sound");
  const tray = $("tray"), trayActions = $("tray-actions");
  const saveBtn = $("save"), againBtn = $("again"), reportBtn = $("report");

  let token = null;
  let tokenAt = 0; // when the token arrived; the server refuses one younger than 1.5 s
  let current = null; // { drawn, mine, slot, swappedAt } for the receipt on show

  // -- small helpers -------------------------------------------------------

  const fmtNum = new Intl.NumberFormat("en-IN");
  const fmtWhen = new Intl.DateTimeFormat("en-IN", {
    timeZone: "Asia/Kolkata", day: "numeric", month: "short", year: "numeric", hour: "numeric", minute: "2-digit",
  });
  const pad = (n) => String(n).padStart(4, "0");
  const when = (unix) => `${fmtWhen.format(new Date(unix * 1000))} IST`;
  const chars = (s) => [...s].length;
  const sentence = (s) => (s ? s.charAt(0).toUpperCase() + s.slice(1).replace(/([^.!?])$/, "$1.") : "");
  const category = () => form.querySelector('input[name="category"]:checked').value;

  function getSeen() {
    try { return JSON.parse(localStorage.getItem(SEEN_KEY)) || []; } catch { return []; }
  }
  function addSeen(id) {
    try { localStorage.setItem(SEEN_KEY, JSON.stringify([...getSeen().filter((x) => x !== id), id].slice(-30))); } catch { /* private mode */ }
  }

  // -- sound: synthesised, no audio files ------------------------------------

  const sound = {
    on: (() => { try { return localStorage.getItem(SOUND_KEY) !== "off"; } catch { return true; } })(),
    ctx: null,
    get() {
      if (!this.on) return null;
      const AC = window.AudioContext || window.webkitAudioContext;
      if (!AC) return null;
      if (!this.ctx) this.ctx = new AC();
      if (this.ctx.state === "suspended") this.ctx.resume();
      return this.ctx;
    },
    noise(ctx, seconds) {
      const buf = ctx.createBuffer(1, Math.ceil(ctx.sampleRate * seconds), ctx.sampleRate);
      const data = buf.getChannelData(0);
      for (let i = 0; i < data.length; i++) data[i] = Math.random() * 2 - 1;
      return buf;
    },
    blip(ctx, at, { freq, dur, gain, type = "sine" }) {
      const osc = ctx.createOscillator(), g = ctx.createGain();
      osc.type = type;
      osc.frequency.setValueAtTime(freq, at);
      g.gain.setValueAtTime(gain, at);
      g.gain.exponentialRampToValueAtTime(0.0001, at + dur);
      osc.connect(g).connect(ctx.destination);
      osc.start(at);
      osc.stop(at + dur + 0.02);
    },
    burst(ctx, at, { dur, gain, freq }) {
      const src = ctx.createBufferSource(), bp = ctx.createBiquadFilter(), g = ctx.createGain();
      src.buffer = this.noise(ctx, dur);
      bp.type = "bandpass"; bp.frequency.value = freq; bp.Q.value = 1.1;
      g.gain.setValueAtTime(gain, at);
      g.gain.exponentialRampToValueAtTime(0.0001, at + dur);
      src.connect(bp).connect(g).connect(ctx.destination);
      src.start(at);
    },
    click() {
      const ctx = this.get(); if (!ctx) return;
      this.burst(ctx, ctx.currentTime, { dur: 0.03, gain: 0.25, freq: 3200 });
    },
    coin() {
      const ctx = this.get(); if (!ctx) return;
      const t = ctx.currentTime;
      this.blip(ctx, t, { freq: 140, dur: 0.12, gain: 0.35 });
      this.burst(ctx, t, { dur: 0.05, gain: 0.3, freq: 1800 });
      this.blip(ctx, t + 0.09, { freq: 1320, dur: 0.08, gain: 0.08, type: "triangle" });
    },
    // One rattle per animation step, so the sound matches the paper's jerky feed.
    print(ms, steps) {
      const ctx = this.get(); if (!ctx) return;
      const t = ctx.currentTime, gap = ms / 1000 / steps;
      for (let i = 0; i < steps; i++) {
        this.burst(ctx, t + i * gap, { dur: gap * 0.7, gain: 0.07 + Math.random() * 0.03, freq: 2300 + Math.random() * 600 });
      }
      this.burst(ctx, t + ms / 1000 + 0.04, { dur: 0.06, gain: 0.22, freq: 900 }); // the tear
    },
  };

  function renderSound() {
    soundBtn.textContent = sound.on ? "Sound on" : "Sound off";
    soundBtn.dataset.on = String(sound.on);
  }
  soundBtn.addEventListener("click", () => {
    sound.on = !sound.on;
    try { localStorage.setItem(SOUND_KEY, sound.on ? "on" : "off"); } catch { /* ignore */ }
    renderSound();
    sound.click();
  });

  // -- the counter and the form token ----------------------------------------

  async function loadStats() {
    try {
      const res = await fetch(API + "/stats", { cache: "no-store" });
      if (!res.ok) throw new Error(String(res.status));
      const s = await res.json();
      token = s.form_token;
      tokenAt = Date.now();
      counterEl.dataset.state = "ok";
      counterEl.textContent = s.total_swaps === 0
        ? "No swaps yet. Yours could be the first."
        : `${fmtNum.format(s.total_swaps)} ${s.total_swaps === 1 ? "swap" : "swaps"} so far, ${fmtNum.format(s.swaps_today)} today`;
    } catch {
      token = null;
      counterEl.dataset.state = "offline";
      counterEl.textContent = "The machine is offline. Try again in a minute.";
    }
  }

  // -- the form ----------------------------------------------------------------

  function updateCount() {
    const n = chars(bodyEl.value);
    countEl.textContent = `${n} of ${MAX}`;
    countEl.dataset.over = String(n > MAX);
  }

  // On a phone, focusing the slip opens the keyboard, which covers this message
  // (it sits below the field). So touch screens get the message scrolled into view instead.
  const finePointer = window.matchMedia("(pointer: fine)");
  function showError(msg, field) {
    errorEl.textContent = msg;
    if (field) field.setAttribute("aria-invalid", "true");
    if (field && finePointer.matches) field.focus();
    else errorEl.scrollIntoView({ behavior: reduceMotion.matches ? "auto" : "smooth", block: "center" });
  }
  function clearError() {
    errorEl.textContent = "";
    bodyEl.removeAttribute("aria-invalid");
  }

  function setBusy(busy) {
    swapBtn.setAttribute("aria-busy", String(busy));
    swapBtn.disabled = busy;
    swapBtn.textContent = busy ? "Printing…" : "Swap it";
  }

  form.addEventListener("change", (e) => {
    if (e.target.name !== "category") return;
    bodyEl.placeholder = SLOTS[category()].prompt;
    sound.click();
  });
  bodyEl.addEventListener("input", () => { updateCount(); if (errorEl.textContent) clearError(); });
  bodyEl.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) form.requestSubmit();
  });

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    clearError();
    const text = bodyEl.value.trim();
    if (chars(text) < MIN) return showError(`Write at least ${MIN} characters, so the next person gets something real.`, bodyEl);
    if (chars(text) > MAX) return showError(`Keep it under ${MAX} characters.`, bodyEl);

    setBusy(true);
    sound.coin();
    try {
      if (!token) await loadStats();
      if (!token) return showError("The machine is offline right now, so nothing was sent. Try again in a minute.");
      const young = 1600 - (Date.now() - tokenAt); // a token fetched just now would be "too fast"
      if (young > 0) await new Promise((r) => setTimeout(r, young));
      const slot = category();
      const res = await fetch(API + "/swap", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          category: slot, body: text, author_tag: tagEl.value.trim(),
          seen: getSeen(), token, website: trapEl.value,
        }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        if (res.status === 400 && /out of date/.test(data.error || "")) token = null;
        return showError(sentence(data.error) || "Something jammed inside the machine. Try again.", bodyEl);
      }
      bodyEl.value = "";
      updateCount();
      printReceipt({ drawn: data.drawn, mine: data.your_receipt, slot, swappedAt: data.swapped_at });
      loadStats();
    } catch {
      showError("Couldn't reach the machine, so nothing was sent. Check your connection and try again.");
    } finally {
      setBusy(false);
    }
  });

  // -- the receipt --------------------------------------------------------------

  /** Song links from the allowlist become links; everything else stays text. */
  function fillBody(el, text, slot) {
    el.textContent = "";
    if (slot !== "song") { el.textContent = text; return; }
    let last = 0;
    for (const m of text.matchAll(/https:\/\/[^\s]+/g)) {
      const raw = m[0].replace(/[.,!?)]+$/, "");
      let url;
      try { url = new URL(raw); } catch { continue; }
      if (!SONG_HOSTS.includes(url.hostname.toLowerCase())) continue;
      el.append(text.slice(last, m.index));
      const a = document.createElement("a");
      a.href = url.href;
      a.textContent = raw;
      a.rel = "noopener noreferrer nofollow";
      a.target = "_blank";
      el.append(a);
      last = m.index + raw.length;
    }
    el.append(text.slice(last));
  }

  function printReceipt(r) {
    current = r;
    const name = SLOTS[r.slot].name;
    const node = $("receipt-tpl").content.firstElementChild.cloneNode(true);
    const q = (sel) => node.querySelector(sel);

    if (r.drawn) {
      q(".r-id").textContent = `#${pad(r.drawn.id)}`;
      q(".r-slot").textContent = name;
      q(".r-from").textContent = r.drawn.author_tag || "Anonymous";
      fillBody(q(".r-body"), r.drawn.body, r.slot);
      addSeen(r.drawn.id);
    } else {
      q(".r-id").textContent = "None yet";
      q(".r-slot").textContent = name;
      q(".r-from").closest("div").remove();
      q(".r-body").textContent = `The ${name.toLowerCase()} slot was empty. Yours is the first one in, so the next person gets it.`;
    }
    q(".r-note").textContent = r.mine.status === "pending"
      ? `Your slip #${pad(r.mine.id)} gets a quick check, then goes to the next person.`
      : `Your slip went in as #${pad(r.mine.id)}. The next ${name.toLowerCase()} swap might get it.`;
    q(".r-printed").textContent = `Printed ${when(r.swappedAt)}`;

    tray.replaceChildren(node);
    trayActions.hidden = false;
    // On a phone the tray sits below the form: bring it into view so the print is seen.
    const box = tray.closest(".tray").getBoundingClientRect();
    if (box.top > window.innerHeight * 0.5 || box.bottom < 0) {
      tray.closest(".tray").scrollIntoView({ behavior: reduceMotion.matches ? "auto" : "smooth", block: "start" });
    }
    saveBtn.disabled = false;
    reportBtn.disabled = !r.drawn;
    reportBtn.hidden = !r.drawn;
    reportBtn.textContent = "Report this slip";

    if (!reduceMotion.matches) {
      const ms = parseFloat(getComputedStyle(document.documentElement).getPropertyValue("--print-dur")) || 1600;
      node.classList.add("is-printing");
      node.addEventListener("animationend", () => node.classList.remove("is-printing"), { once: true });
      sound.print(ms, 32);
    } else {
      sound.click();
    }
  }

  againBtn.addEventListener("click", () => {
    sound.click();
    bodyEl.focus({ preventScroll: true });
    form.scrollIntoView({ behavior: reduceMotion.matches ? "auto" : "smooth", block: "start" });
  });

  reportBtn.addEventListener("click", async () => {
    if (!current?.drawn) return;
    reportBtn.disabled = true;
    reportBtn.setAttribute("aria-busy", "true");
    try {
      const res = await fetch(API + "/report", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id: current.drawn.id }),
      });
      if (res.ok) reportBtn.textContent = "Reported. Thanks for keeping it clean.";
      else if (res.status === 404) reportBtn.textContent = "Already taken out of the machine.";
      else if (res.status === 429) { reportBtn.textContent = "Too many reports this hour. Try later."; reportBtn.disabled = false; }
      else throw new Error(String(res.status));
    } catch {
      reportBtn.textContent = "Couldn't send the report. Tap to try again.";
      reportBtn.disabled = false;
    } finally {
      reportBtn.removeAttribute("aria-busy");
    }
  });

  // -- save the receipt as a Story-sized picture ------------------------------------

  function wrapLines(ctx, text, max) {
    const lines = [];
    for (const para of text.split("\n")) {
      let line = "";
      for (const word of para.split(/\s+/)) {
        const tryLine = line ? `${line} ${word}` : word;
        if (ctx.measureText(tryLine).width <= max) { line = tryLine; continue; }
        if (line) lines.push(line);
        line = word;
        while (ctx.measureText(line).width > max) { // a word longer than the line
          let cut = line.length - 1;
          while (cut > 1 && ctx.measureText(line.slice(0, cut)).width > max) cut--;
          lines.push(line.slice(0, cut));
          line = line.slice(cut);
        }
      }
      lines.push(line);
    }
    return lines;
  }

  async function drawReceipt() {
    await document.fonts.ready;
    const css = getComputedStyle(document.documentElement);
    const v = (name) => css.getPropertyValue(name).trim();
    const mono = v("--font-outlier"), sans = v("--font-body");
    const W = 1080, H = 1920, RW = 800, PX = 64, ZZ = 22;
    const canvas = document.createElement("canvas");
    canvas.width = W; canvas.height = H;
    const ctx = canvas.getContext("2d");

    const node = tray.querySelector(".receipt");
    const rows = [...node.querySelectorAll(".r-meta div")].map((d) => [d.querySelector("dt").textContent, d.querySelector("dd").textContent]);
    const body = node.querySelector(".r-body").textContent;
    const note = node.querySelector(".r-note").textContent;
    const printed = node.querySelector(".r-printed").textContent;

    // Measure first, then paint.
    ctx.font = `700 52px ${mono}`;
    const bodyLines = wrapLines(ctx, body, RW - PX * 2);
    ctx.font = `400 32px ${mono}`;
    const noteLines = wrapLines(ctx, note, RW - PX * 2);
    const RH = 72 + 50 + 40 + rows.length * 50 + 40 + 40 + bodyLines.length * 70 + 40 + 40 + noteLines.length * 44 + 30 + 44 + 72 + ZZ;
    const RX = (W - RW) / 2, RY = Math.max(300, (H - RH) / 2 + 40);

    ctx.fillStyle = v("--color-paper");
    ctx.fillRect(0, 0, W, H);
    ctx.fillStyle = v("--color-ink");
    ctx.font = `700 76px ${sans}`;
    ctx.textAlign = "center";
    ctx.fillText("Give one, get one", W / 2, Math.min(200, RY - 80));

    // The slip, with its serrated bottom edge.
    ctx.fillStyle = v("--color-slip");
    ctx.beginPath();
    ctx.moveTo(RX, RY);
    ctx.lineTo(RX + RW, RY);
    ctx.lineTo(RX + RW, RY + RH - ZZ);
    for (let x = RX + RW; x > RX; x -= ZZ * 2) {
      ctx.lineTo(x - ZZ, RY + RH);
      ctx.lineTo(Math.max(RX, x - ZZ * 2), RY + RH - ZZ);
    }
    ctx.closePath();
    ctx.fill();

    const ink = v("--color-slip-ink"), faint = v("--color-slip-faint");
    const dashed = (y) => {
      ctx.save();
      ctx.strokeStyle = faint; ctx.lineWidth = 3; ctx.setLineDash([12, 10]);
      ctx.beginPath(); ctx.moveTo(RX + PX, y); ctx.lineTo(RX + RW - PX, y); ctx.stroke();
      ctx.restore();
    };
    let y = RY + 72 + 40;
    ctx.fillStyle = ink; ctx.font = `700 40px ${mono}`; ctx.textAlign = "center";
    ctx.fillText("Give one, get one", W / 2, y);
    y += 50; dashed(y); y += 40;
    ctx.font = `400 32px ${mono}`;
    for (const [dt, dd] of rows) {
      y += 50 - 18;
      ctx.textAlign = "left"; ctx.fillStyle = faint; ctx.fillText(dt, RX + PX, y);
      ctx.textAlign = "right"; ctx.fillStyle = ink; ctx.fillText(dd, RX + RW - PX, y);
      y += 18;
    }
    y += 40; dashed(y); y += 40;
    ctx.textAlign = "left"; ctx.fillStyle = ink; ctx.font = `700 52px ${mono}`;
    for (const line of bodyLines) { y += 70; ctx.fillText(line, RX + PX, y - 16); }
    y += 40; dashed(y); y += 40;
    ctx.font = `400 32px ${mono}`;
    for (const line of noteLines) { y += 44; ctx.fillText(line, RX + PX, y - 10); }
    y += 30 + 44;
    ctx.textAlign = "center"; ctx.fillStyle = faint;
    ctx.fillText(printed, W / 2, y - 10);

    ctx.fillStyle = v("--color-ink");
    ctx.font = `400 36px ${sans}`;
    const where = location.host ? `Swap yours at ${location.host}${location.pathname.replace(/index\.html$/, "")}` : "Give one, get one";
    ctx.fillText(where, W / 2, H - 120);
    return canvas;
  }

  saveBtn.addEventListener("click", async () => {
    if (!tray.querySelector(".receipt")) return;
    sound.click();
    saveBtn.disabled = true;
    saveBtn.setAttribute("aria-busy", "true");
    try {
      const canvas = await drawReceipt();
      const blob = await new Promise((resolve) => canvas.toBlob(resolve, "image/png"));
      const name = `receipt-${current?.drawn ? pad(current.drawn.id) : "empty"}.png`;
      const file = new File([blob], name, { type: "image/png" });
      if (navigator.canShare?.({ files: [file] })) {
        try { await navigator.share({ files: [file], title: "Give one, get one" }); return; }
        catch (err) { if (err.name === "AbortError") return; }
      }
      const a = document.createElement("a");
      a.href = URL.createObjectURL(blob);
      a.download = name;
      a.click();
      setTimeout(() => URL.revokeObjectURL(a.href), 4000);
    } finally {
      saveBtn.disabled = false;
      saveBtn.removeAttribute("aria-busy");
    }
  });

  // -- start ------------------------------------------------------------------------

  renderSound();
  updateCount();
  bodyEl.placeholder = SLOTS[category()].prompt;
  loadStats();
})();
