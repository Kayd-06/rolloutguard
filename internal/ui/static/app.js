// RolloutGuard embedded dashboard. Vanilla JS, no build step, no external resources.
// All dynamic Kubernetes strings are inserted with textContent / DOM APIs, never by assigning HTML strings.
(function () {
  "use strict";

  var SVG_NS = "http://www.w3.org/2000/svg";
  var ALPHA_REF = 0.05; // reference significance level drawn on the p-value meter

  var state = {
    snapshot: null,
    selected: null, // "namespace/name"
    namespace: "",
    phase: "",
    search: "",
    detailSig: "",
  };

  var reduceMotion = window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches;
  // Pointer-tracked tilt is skipped only for prefers-reduced-motion.

  var $ = function (id) { return document.getElementById(id); };

  function el(tag, className, text) {
    var node = document.createElement(tag);
    if (className) { node.className = className; }
    if (text !== undefined && text !== null) { node.textContent = String(text); }
    return node;
  }

  function clear(node) {
    while (node.firstChild) { node.removeChild(node.firstChild); }
  }

  function keyOf(r) { return r.namespace + "/" + r.name; }

  function clampWeight(w) {
    w = Number(w) || 0;
    return Math.max(0, Math.min(100, w));
  }

  function fmtTime(t) {
    if (!t) { return "-"; }
    var d = new Date(t);
    if (isNaN(d.getTime()) || d.getUTCFullYear() < 1971) { return "-"; }
    return d.toLocaleString();
  }

  function fmtDuration(s) {
    // Go durations look like "2m0s"; trim zero seconds for display.
    return String(s || "").replace(/m0s$/, "m").replace(/h0m$/, "h");
  }

  function knownPhase(phase) {
    var known = ["Initializing", "Progressing", "Analyzing", "Promoting", "RollingBack", "Succeeded", "Degraded"];
    return known.indexOf(phase) >= 0 ? phase : "Unknown";
  }

  function phaseBadge(r) {
    var wrap = el("span");
    wrap.appendChild(el("span", "badge phase-" + knownPhase(r.phase), r.phase || "Unknown"));
    if (r.paused) { wrap.appendChild(el("span", "tag tag-amber", "Paused")); }
    if (r.waitingForApproval) { wrap.appendChild(el("span", "tag tag-amber", "Approval")); }
    if (r.abort) { wrap.appendChild(el("span", "tag tag-crimson", "Abort")); }
    if (r.strategy === "BlueGreen") { wrap.appendChild(el("span", "tag tag-cyan", "Blue-Green")); }
    return wrap;
  }

  function verdictClass(v) {
    return ["Pass", "Fail", "Inconclusive"].indexOf(v) >= 0 ? v : "Inconclusive";
  }

  function verdictPill(stat) {
    var v = stat && stat.verdict ? stat.verdict : "";
    return el("span", "badge verdict-" + verdictClass(v), v || "Unknown");
  }

  function splitBar(weight) {
    var canary = clampWeight(weight);
    var stable = 100 - canary;
    var wrap = el("div", "split");
    var bar = el("div", "split-bar");
    bar.setAttribute("role", "img");
    bar.setAttribute("aria-label", "Stable " + stable + "%, canary " + canary + "%");
    var s = el("div", "split-stable");
    s.style.width = stable + "%";
    var c = el("div", "split-canary");
    c.style.width = canary + "%";
    bar.appendChild(s);
    bar.appendChild(c);
    var legend = el("div", "split-legend");
    var ls = el("span");
    ls.appendChild(el("span", "dot dot-stable"));
    ls.appendChild(document.createTextNode(stable + "%"));
    var lc = el("span");
    lc.appendChild(el("span", "dot dot-canary"));
    lc.appendChild(document.createTextNode(canary + "%"));
    legend.appendChild(ls);
    legend.appendChild(lc);
    wrap.appendChild(bar);
    wrap.appendChild(legend);
    return wrap;
  }

  function matches(r) {
    if (state.namespace && r.namespace !== state.namespace) { return false; }
    if (state.phase && r.phase !== state.phase) { return false; }
    if (state.search) {
      var q = state.search.toLowerCase();
      var hay = [r.name, r.namespace, r.canaryImage, r.stableImage, r.targetDeployment].join(" ").toLowerCase();
      if (hay.indexOf(q) < 0) { return false; }
    }
    return true;
  }

  function visibleRollouts() {
    var snap = state.snapshot;
    if (!snap) { return []; }
    return (snap.rollouts || []).filter(matches);
  }

  function summarize(list) {
    var s = { total: list.length, progressing: 0, waitingApproval: 0, paused: 0, succeeded: 0, rolledBack: 0 };
    list.forEach(function (r) {
      if (["Initializing", "Progressing", "Analyzing", "Promoting", "RollingBack"].indexOf(r.phase) >= 0) { s.progressing++; }
      if (r.phase === "Succeeded") { s.succeeded++; }
      if (r.phase === "Degraded") { s.rolledBack++; }
      if (r.waitingForApproval) { s.waitingApproval++; }
      if (r.paused) { s.paused++; }
    });
    return s;
  }

  function renderNamespaces(namespaces) {
    var sel = $("namespace-filter");
    var current = state.namespace;
    clear(sel);
    var all = el("option", "", "All namespaces");
    all.value = "";
    sel.appendChild(all);
    (namespaces || []).forEach(function (ns) {
      var o = el("option", "", ns);
      o.value = ns;
      sel.appendChild(o);
    });
    sel.value = current;
    if (sel.value !== current) {
      state.namespace = "";
      sel.value = "";
    }
  }

  function renderList(list) {
    var body = $("rollout-rows");
    clear(body);
    $("empty").hidden = list.length > 0;
    $("list-count").textContent = list.length + (list.length === 1 ? " rollout" : " rollouts");
    list.forEach(function (r) {
      var tr = el("tr");
      tr.tabIndex = 0;
      tr.dataset.key = keyOf(r);
      if (state.selected === keyOf(r)) {
        tr.className = "selected";
        tr.setAttribute("aria-selected", "true");
      }

      var name = el("td");
      name.appendChild(el("div", "rollout-name", r.name));
      name.appendChild(el("div", "rollout-ns", r.namespace));
      tr.appendChild(name);

      var phase = el("td");
      phase.appendChild(phaseBadge(r));
      tr.appendChild(phase);

      var imgCell = el("td", "mono", shortImage(r.canaryImage));
      if (r.canaryImage) { imgCell.title = r.canaryImage; }
      tr.appendChild(imgCell);

      var split = el("td");
      split.appendChild(splitBar(r.currentWeight));
      tr.appendChild(split);

      var steps = (r.steps || []).length;
      var stepText = steps ? Math.min(r.currentStepIndex + 1, steps) + "/" + steps : "-";
      if (r.strategy === "BlueGreen") { stepText = (r.blueGreen && r.blueGreen.stateLabel) || "Blue-Green"; }
      if (r.phase === "Succeeded" && steps) { stepText = steps + "/" + steps; }
      tr.appendChild(el("td", "step-cell ta-r", stepText));

      var stat = el("td");
      if (r.lastStatisticalAnalysis) {
        stat.appendChild(verdictPill(r.lastStatisticalAnalysis));
      } else {
        stat.appendChild(el("span", "muted", "\u2014"));
      }
      tr.appendChild(stat);

      var select = function () {
        state.selected = keyOf(r);
        render();
      };
      tr.addEventListener("click", select);
      tr.addEventListener("keydown", function (e) {
        if (e.key === "Enter" || e.key === " ") { e.preventDefault(); select(); }
      });
      body.appendChild(tr);
    });
  }

  /* ---------------- Detail panel ---------------- */

  function section(title, hint) {
    var panel = el("section", "panel reveal");
    var head = el("div", "section-head");
    head.appendChild(el("h3", "", title));
    if (hint) { head.appendChild(el("span", "hint", hint)); }
    var body = el("div", "section");
    body.appendChild(head);
    panel.appendChild(body);
    return { panel: panel, body: body, head: head };
  }

  function metaItem(dl, label, value, mono) {
    var d = el("div");
    d.appendChild(el("dt", "", label));
    var dd = el("dd", mono ? "mono" : "", value === undefined || value === null || value === "" ? "-" : value);
    if (mono && value) { dd.title = String(value); }
    d.appendChild(dd);
    dl.appendChild(d);
  }

  /* ---- Copy kubectl command chips ---- */

  function copyText(text) {
    if (navigator.clipboard && window.isSecureContext) {
      return navigator.clipboard.writeText(text).catch(function () { return legacyCopy(text); });
    }
    return legacyCopy(text);
  }

  function legacyCopy(text) {
    return new Promise(function (resolve, reject) {
      var ta = document.createElement("textarea");
      ta.value = text;
      ta.setAttribute("readonly", "");
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      var ok = false;
      try { ok = document.execCommand("copy"); } catch (e) { ok = false; }
      document.body.removeChild(ta);
      if (ok) { resolve(); } else { reject(new Error("copy failed")); }
    });
  }

  var toastTimer = null;
  function toast(message, warn) {
    var t = $("toast");
    t.textContent = message;
    t.className = "toast" + (warn ? " warn" : "");
    t.hidden = false;
    // Force a reflow so the transition replays.
    void t.offsetWidth;
    t.classList.add("show");
    if (toastTimer) { clearTimeout(toastTimer); }
    toastTimer = setTimeout(function () {
      t.classList.remove("show");
      setTimeout(function () { t.hidden = true; }, 260);
    }, 2200);
  }

  function copyIcon() {
    var svg = document.createElementNS(SVG_NS, "svg");
    svg.setAttribute("viewBox", "0 0 16 16");
    svg.setAttribute("width", "12");
    svg.setAttribute("height", "12");
    svg.setAttribute("aria-hidden", "true");
    var a = document.createElementNS(SVG_NS, "rect");
    a.setAttribute("x", "5"); a.setAttribute("y", "5"); a.setAttribute("width", "8"); a.setAttribute("height", "9"); a.setAttribute("rx", "1.5");
    a.setAttribute("fill", "none"); a.setAttribute("stroke", "currentColor"); a.setAttribute("stroke-width", "1.3");
    var b = document.createElementNS(SVG_NS, "path");
    b.setAttribute("d", "M3 10.5V3.5A1.5 1.5 0 0 1 4.5 2H10");
    b.setAttribute("fill", "none"); b.setAttribute("stroke", "currentColor"); b.setAttribute("stroke-width", "1.3");
    svg.appendChild(a);
    svg.appendChild(b);
    return svg;
  }

  function commandChips(r) {
    var wrap = el("div", "chips");
    wrap.appendChild(el("span", "chips-label", "copy"));
    var target = r.name + " -n " + r.namespace;
    [
      ["promote", "kubectl rolloutguard promote " + target],
      ["abort", "kubectl rolloutguard abort " + target],
      ["watch", "kubectl rolloutguard watch " + target],
      ["undo", "kubectl rolloutguard undo " + target],
    ].forEach(function (pair) {
      var btn = el("button", "chip");
      btn.type = "button";
      btn.title = pair[1];
      btn.setAttribute("aria-label", "Copy: " + pair[1]);
      btn.appendChild(copyIcon());
      btn.appendChild(el("span", "chip-verb", pair[0]));
      btn.addEventListener("click", function () {
        copyText(pair[1]).then(function () {
          btn.classList.add("copied");
          setTimeout(function () { btn.classList.remove("copied"); }, 1200);
          toast("Copied: " + pair[1]);
        }).catch(function () {
          toast("Copy failed. Command: " + pair[1], true);
        });
      });
      wrap.appendChild(btn);
    });
    return wrap;
  }

  /* ---- Live traffic flow visualizer (2D canvas with perspective floor) ---- */

  var flow = null; // { canvas, ctx, model, particles, raf, last, w, h }

  function stopFlow() {
    if (flow && flow.raf) { cancelAnimationFrame(flow.raf); }
    flow = null;
  }

  function imageRepo(img) {
    if (!img) { return ""; }
    var repo = img.slice(img.lastIndexOf("/") + 1);
    var i = repo.lastIndexOf(":");
    if (i > 0) { repo = repo.slice(0, i); }
    return repo.length > 14 ? repo.slice(0, 13) + "\u2026" : repo;
  }

  function shortImage(img) {
    if (!img) { return "-"; }
    return img.slice(img.lastIndexOf("/") + 1);
  }

  function startFlow(canvas, r) {
    stopFlow();
    var t = r.traffic || {};
    var weight = clampWeight(r.phase === "Succeeded" ? 100 : r.currentWeight);
    if (r.phase === "Degraded") { weight = 0; }
    flow = {
      canvas: canvas,
      ctx: canvas.getContext("2d"),
      model: {
        weight: weight,
        gateway: t.mode === "gateway",
        route: t.httpRoute || "",
        mirror: !!t.mirror,
        mirrorPercent: t.mirrorPercent === undefined || t.mirrorPercent === null ? 100 : t.mirrorPercent,
        header: !!t.headerRouting,
        headerLabel: t.headerRouting ? (t.headerName + ": " + t.headerValue) : "",
        stableTag: imageRepo(r.stableImage),
        canaryTag: imageRepo(r.canaryImage),
        paused: !!r.paused,
        phase: r.phase,
        blueGreen: r.strategy === "BlueGreen",
        previewReady: !!(r.blueGreen && r.blueGreen.previewReady),
      },
      particles: [],
      raf: 0,
      last: 0,
      w: 0,
      h: 0,
      spawnAcc: 0,
      mirrorAcc: 0,
      headerAcc: 0,
    };
    resizeFlow();
    if (reduceMotion) {
      drawFlow(0);
    } else {
      flow.raf = requestAnimationFrame(flowFrame);
    }
  }

  function resizeFlow() {
    if (!flow) { return; }
    var rect = flow.canvas.getBoundingClientRect();
    var dpr = Math.min(window.devicePixelRatio || 1, 2);
    flow.w = Math.max(320, rect.width);
    flow.h = Math.max(180, rect.height);
    flow.canvas.width = Math.round(flow.w * dpr);
    flow.canvas.height = Math.round(flow.h * dpr);
    flow.ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  }

  function bez(p0, p1, p2, p3, t) {
    var u = 1 - t;
    return {
      x: u * u * u * p0.x + 3 * u * u * t * p1.x + 3 * u * t * t * p2.x + t * t * t * p3.x,
      y: u * u * u * p0.y + 3 * u * u * t * p1.y + 3 * u * t * t * p2.y + t * t * t * p3.y,
    };
  }

  function flowGeometry() {
    var w = flow.w, h = flow.h;
    var src = { x: w * 0.13, y: h * 0.50 };
    var split = { x: w * 0.40, y: h * 0.50 };
    var stable = { x: w * 0.86, y: h * 0.27 };
    var canary = { x: w * 0.86, y: h * 0.73 };
    return { src: src, split: split, stable: stable, canary: canary };
  }

  function lanePoint(g, lane, t) {
    if (t < 0.38) {
      var tt = t / 0.38;
      return { x: g.src.x + (g.split.x - g.src.x) * tt, y: g.src.y };
    }
    var u = (t - 0.38) / 0.62;
    var end = lane === "canary" ? g.canary : g.stable;
    var lift = lane === "mirror" ? 26 : 0;
    return bez(g.split, { x: g.split.x + (end.x - g.split.x) * 0.55, y: g.split.y - lift },
      { x: g.split.x + (end.x - g.split.x) * 0.45, y: end.y - lift }, end, u);
  }

  function spawnParticle(kind) {
    var m = flow.model;
    var lane;
    if (kind === "mirror") {
      lane = "mirror";
    } else if (kind === "header") {
      lane = "canary";
    } else {
      lane = Math.random() * 100 < m.weight ? "canary" : "stable";
    }
    flow.particles.push({ lane: lane, kind: kind || "normal", t: 0, speed: 0.32 + Math.random() * 0.12, size: 1.6 + Math.random() * 1.2 });
  }

  function flowFrame(ts) {
    if (!flow) { return; }
    var dt = flow.last ? Math.min(0.05, (ts - flow.last) / 1000) : 0.016;
    flow.last = ts;
    var m = flow.model;
    var rate = m.paused ? 4 : 16; // particles per second
    flow.spawnAcc += dt * rate;
    while (flow.spawnAcc >= 1) { flow.spawnAcc -= 1; spawnParticle("normal"); }
    if (m.mirror) {
      flow.mirrorAcc += dt * rate * (m.mirrorPercent / 100) * 0.6;
      while (flow.mirrorAcc >= 1) { flow.mirrorAcc -= 1; spawnParticle("mirror"); }
    }
    if (m.header) {
      flow.headerAcc += dt * 3;
      while (flow.headerAcc >= 1) { flow.headerAcc -= 1; spawnParticle("header"); }
    }
    var speedMul = m.paused ? 0.25 : 1;
    flow.particles.forEach(function (p) {
      var laneBoost = p.lane === "canary" ? 0.85 + m.weight / 200 : 0.85 + (100 - m.weight) / 200;
      p.t += dt * p.speed * speedMul * laneBoost;
    });
    flow.particles = flow.particles.filter(function (p) { return p.t < 1; });
    if (flow.particles.length > 400) { flow.particles.splice(0, flow.particles.length - 400); }
    drawFlow(ts);
    flow.raf = requestAnimationFrame(flowFrame);
  }

  function roundRect(ctx, x, y, w, h, r) {
    ctx.beginPath();
    ctx.moveTo(x + r, y);
    ctx.arcTo(x + w, y, x + w, y + h, r);
    ctx.arcTo(x + w, y + h, x, y + h, r);
    ctx.arcTo(x, y + h, x, y, r);
    ctx.arcTo(x, y, x + w, y, r);
    ctx.closePath();
  }

  function drawNode(ctx, x, y, w, h, title, sub, color, glow) {
    ctx.save();
    // extruded base for depth
    ctx.fillStyle = "rgba(0,0,0,0.55)";
    roundRect(ctx, x - w / 2 + 3, y - h / 2 + 5, w, h, 5);
    ctx.fill();
    var grad = ctx.createLinearGradient(0, y - h / 2, 0, y + h / 2);
    grad.addColorStop(0, "#1c242d");
    grad.addColorStop(1, "#10151b");
    ctx.fillStyle = grad;
    roundRect(ctx, x - w / 2, y - h / 2, w, h, 5);
    ctx.fill();
    ctx.lineWidth = 1;
    ctx.strokeStyle = glow ? color : "#34414e";
    if (glow) { ctx.shadowColor = color; ctx.shadowBlur = 12; }
    ctx.stroke();
    ctx.shadowBlur = 0;
    ctx.fillStyle = color;
    ctx.fillRect(x - w / 2, y - h / 2 + 5, 2, h - 10);
    ctx.fillStyle = "#e4e9ee";
    ctx.font = "600 11px ui-monospace, Menlo, Consolas, monospace";
    ctx.textAlign = "center";
    ctx.textBaseline = "middle";
    ctx.fillText(title, x + 1, y - (sub ? 6 : 0));
    if (sub) {
      ctx.fillStyle = "#8b98a5";
      ctx.font = "10px ui-monospace, Menlo, Consolas, monospace";
      ctx.fillText(sub, x + 1, y + 8);
    }
    ctx.restore();
  }

  function drawLane(ctx, g, lane, color, dashed, width) {
    ctx.save();
    ctx.beginPath();
    for (var i = 0; i <= 40; i++) {
      var p = lanePoint(g, lane, i / 40);
      if (i === 0) { ctx.moveTo(p.x, p.y); } else { ctx.lineTo(p.x, p.y); }
    }
    ctx.strokeStyle = color;
    ctx.lineWidth = width;
    ctx.lineCap = "round";
    if (dashed) { ctx.setLineDash([4, 5]); }
    ctx.stroke();
    ctx.restore();
  }

  function drawFlow(ts) {
    if (!flow) { return; }
    var ctx = flow.ctx, w = flow.w, h = flow.h, m = flow.model;
    var g = flowGeometry();
    ctx.clearRect(0, 0, w, h);

    // Perspective floor grid.
    var horizon = h * 0.12;
    var floorBottom = h * 0.98;
    ctx.save();
    ctx.strokeStyle = "rgba(120, 150, 170, 0.10)";
    ctx.lineWidth = 1;
    var vx = w * 0.5;
    for (var i = -8; i <= 8; i++) {
      ctx.beginPath();
      ctx.moveTo(vx + i * 14, horizon);
      ctx.lineTo(vx + i * w * 0.11, floorBottom);
      ctx.stroke();
    }
    for (var j = 0; j < 9; j++) {
      var f = j / 8;
      var y = horizon + (floorBottom - horizon) * (f * f);
      ctx.beginPath();
      ctx.moveTo(0, y);
      ctx.lineTo(w, y);
      ctx.stroke();
    }
    ctx.restore();

    var stableShare = 100 - m.weight;
    drawLane(ctx, g, "stable", "rgba(76, 141, 255, " + (0.18 + 0.35 * stableShare / 100).toFixed(3) + ")", false, 1.5 + 3 * stableShare / 100);
    drawLane(ctx, g, "canary", "rgba(242, 163, 58, " + (0.18 + 0.35 * m.weight / 100).toFixed(3) + ")", false, 1.5 + 3 * m.weight / 100);
    if (m.mirror) {
      drawLane(ctx, g, "mirror", "rgba(56, 214, 240, 0.55)", true, 1.4);
    }
    if (m.blueGreen && m.previewReady && m.weight < 100 && m.phase !== "Degraded") {
      drawLane(ctx, g, "canary", "rgba(47, 214, 138, 0.55)", true, 1.4);
      ctx.save();
      ctx.font = "10px ui-monospace, Menlo, Consolas, monospace";
      ctx.fillStyle = "#6fe3ad";
      ctx.textAlign = "left";
      ctx.fillText("preview lane (test traffic only)", g.split.x + 10, h * 0.40);
      ctx.restore();
    }

    // Static particles for reduced motion.
    var particles = flow.particles;
    if (reduceMotion) {
      particles = [];
      for (var k = 0; k < 14; k++) {
        var tt = (k + 0.5) / 14;
        particles.push({ lane: (k % 100) < m.weight ? "canary" : "stable", kind: "normal", t: tt, size: 2 });
      }
    }
    particles.forEach(function (p) {
      var pt = lanePoint(g, p.lane, p.t);
      var color = p.lane === "canary" ? "#f7bb62" : "#6aa2ff";
      if (p.kind === "mirror") { color = "#38d6f0"; }
      if (p.kind === "header") { color = "#2fd68a"; }
      var depth = 0.7 + 0.5 * p.t;
      ctx.save();
      ctx.fillStyle = color;
      ctx.shadowColor = color;
      ctx.shadowBlur = 8;
      ctx.beginPath();
      if (p.kind === "mirror") {
        ctx.rect(pt.x - p.size * depth, pt.y - p.size * depth, p.size * 2 * depth, p.size * 2 * depth);
      } else {
        ctx.arc(pt.x, pt.y, p.size * depth, 0, Math.PI * 2);
      }
      ctx.fill();
      ctx.restore();
    });

    // Nodes.
    drawNode(ctx, g.src.x, g.src.y, 92, 40, m.gateway ? "GATEWAY" : "SERVICE", m.gateway ? "HTTPRoute" : "replica ratio", "#b4bec8", false);
    if (m.blueGreen) {
      drawNode(ctx, g.split.x, g.split.y, 64, 30, "ACTIVE", m.weight >= 100 ? "green" : "blue", "#38d6f0", true);
      drawNode(ctx, g.stable.x, g.stable.y, 118, 42, "BLUE", (m.stableTag || "blue") + "  ·  " + stableShare + "%", "#4c8dff", stableShare > 0);
      drawNode(ctx, g.canary.x, g.canary.y, 118, 42, "GREEN", (m.canaryTag || "green") + "  ·  " + m.weight + "%", "#2fd68a", m.weight > 0 || m.previewReady);
    } else {
      drawNode(ctx, g.split.x, g.split.y, 64, 30, "SPLIT", m.weight + "% canary", "#38d6f0", true);
      drawNode(ctx, g.stable.x, g.stable.y, 118, 42, "STABLE", (m.stableTag || "stable") + "  \u00b7  " + stableShare + "%", "#4c8dff", stableShare > 0);
      drawNode(ctx, g.canary.x, g.canary.y, 118, 42, "CANARY", (m.canaryTag || "canary") + "  \u00b7  " + m.weight + "%", "#f2a33a", m.weight > 0);
    }

    // Header route pill.
    if (m.header) {
      var label = "HEADER " + m.headerLabel + " \u2192 canary";
      ctx.save();
      ctx.font = "600 10px ui-monospace, Menlo, Consolas, monospace";
      var tw = ctx.measureText(label).width + 16;
      var px = g.split.x + (g.canary.x - g.split.x) * 0.42 - tw / 2;
      var py = h * 0.92;
      roundRect(ctx, px, py - 9, tw, 18, 9);
      ctx.fillStyle = "rgba(47, 214, 138, 0.14)";
      ctx.fill();
      ctx.strokeStyle = "rgba(47, 214, 138, 0.55)";
      ctx.stroke();
      ctx.fillStyle = "#6fe3ad";
      ctx.textAlign = "center";
      ctx.textBaseline = "middle";
      ctx.fillText(label, px + tw / 2, py);
      ctx.restore();
    }
    if (m.mirror) {
      ctx.save();
      ctx.font = "10px ui-monospace, Menlo, Consolas, monospace";
      ctx.fillStyle = "#38d6f0";
      ctx.textAlign = "left";
      ctx.fillText("mirror " + m.mirrorPercent + "% (shadow)", g.split.x + 10, h * 0.40);
      ctx.restore();
    }
    if (m.paused) {
      ctx.save();
      ctx.font = "600 10px ui-monospace, Menlo, Consolas, monospace";
      ctx.fillStyle = "#f8cf7e";
      ctx.textAlign = "right";
      ctx.fillText("PAUSED", w - 12, 16);
      ctx.restore();
    }
  }

  function renderFlow(r) {
    var panel = el("section", "panel flow-card tilt-card reveal");
    var head = el("div", "panel-head");
    var h2 = el("h2");
    h2.appendChild(el("span", "head-tick"));
    h2.appendChild(document.createTextNode("Live traffic flow"));
    head.appendChild(h2);
    var t = r.traffic || {};
    head.appendChild(el("span", "muted num", t.mode === "gateway" ? "gateway api \u00b7 " + (t.httpRoute || "") : "replica-ratio routing"));
    panel.appendChild(head);
    var wrap = el("div", "flow-wrap");
    var canvas = el("canvas", "flow-canvas");
    canvas.setAttribute("role", "img");
    canvas.setAttribute("aria-label", "Traffic flow: " + (100 - clampWeight(r.currentWeight)) + "% stable, " + clampWeight(r.currentWeight) + "% canary");
    wrap.appendChild(canvas);
    panel.appendChild(wrap);
    var legend = el("div", "flow-legend");
    var bg = r.strategy === "BlueGreen";
    legend.appendChild(el("span", "badge phase-Progressing", (bg ? "blue " : "stable ") + (100 - clampWeight(r.currentWeight)) + "%"));
    var cb = el("span", "badge", (bg ? "green " : "canary ") + clampWeight(r.currentWeight) + "%");
    cb.style.color = "#f7bb62";
    cb.style.borderColor = "rgba(242, 163, 58, 0.4)";
    legend.appendChild(cb);
    if (t.headerRouting) { legend.appendChild(el("span", "tag", "header route " + t.headerName + "=" + t.headerValue)); }
    if (bg && r.blueGreen) { legend.appendChild(el("span", "tag tag-cyan", "blue-green · " + (r.blueGreen.stateLabel || "pending"))); }
    if (bg && r.blueGreen && r.blueGreen.previewReady && clampWeight(r.currentWeight) < 100) { legend.appendChild(el("span", "tag", "preview lane")); }
    if (t.mirror) { legend.appendChild(el("span", "tag tag-cyan", "mirror " + (t.mirrorPercent === undefined || t.mirrorPercent === null ? 100 : t.mirrorPercent) + "%")); }
    panel.appendChild(legend);
    return { panel: panel, canvas: canvas };
  }

  /* ---- Steps ---- */

  function renderSteps(r) {
    var steps = r.steps || [];
    if (r.strategy === "BlueGreen") { return renderBlueGreen(r); }
    var s = section("Canary steps", steps.length ? "step " + Math.min(r.currentStepIndex + 1, steps.length) + " of " + steps.length : "");
    if (!steps.length) {
      s.body.appendChild(el("p", "muted", "No steps defined."));
      return s.panel;
    }
    var ol = el("ol", "steps");
    var fills = [];
    steps.forEach(function (st, i) {
      var cls = "step";
      var stateLabel = "";
      if (r.phase === "Succeeded") {
        cls += " done";
      } else if (i < r.currentStepIndex) {
        cls += " done";
      } else if (i === r.currentStepIndex) {
        if (r.phase === "Degraded") { cls += " failed"; stateLabel = "rolled back"; }
        else { cls += " active"; stateLabel = r.waitingForApproval ? "gate" : (r.paused ? "paused" : "active"); }
      }
      var li = el("li", cls);
      if (stateLabel) { li.appendChild(el("span", "step-state", stateLabel)); }
      var top = el("div", "step-top");
      top.appendChild(el("span", "step-idx", "STEP " + (i + 1)));
      top.appendChild(el("span", "step-weight", clampWeight(st.setWeight) + "%"));
      li.appendChild(top);
      var track = el("div", "step-track");
      var fill = el("div", "step-fill");
      track.appendChild(fill);
      li.appendChild(track);
      fills.push(fill);
      var meta = el("div", "step-meta");
      if (st.pause) { meta.appendChild(el("span", "", "pause " + fmtDuration(st.pause))); }
      if (st.manualGate) {
        var waiting = r.waitingForApproval && i === r.currentStepIndex;
        meta.appendChild(el("span", "gate" + (waiting ? " waiting" : ""), waiting ? "\u2691 awaiting approval" : "\u2691 manual gate"));
      }
      if (!st.pause && !st.manualGate) { meta.appendChild(el("span", "", "auto")); }
      li.appendChild(meta);
      ol.appendChild(li);
    });
    s.body.appendChild(ol);
    // Animate fills in from zero on first paint of this detail.
    requestAnimationFrame(function () {
      fills.forEach(function (f) { f.style.width = ""; });
    });
    return s.panel;
  }

  function renderBlueGreen(r) {
    var b = r.blueGreen || {};
    var s = section("Blue-Green strategy", b.stateLabel || "pending");
    var wrap = el("div", "badges");
    wrap.appendChild(rbadge("state", b.stateLabel || "pending", true));
    var green = b.activeSelector === "green" && r.phase !== "Degraded";
    wrap.appendChild(rbadge("active revision", green ? "green (new)" : "blue (previous)", true));
    wrap.appendChild(rbadge("preview ready", b.previewReady ? "yes" : "no", !!b.previewReady));
    wrap.appendChild(rbadge("active svc", b.activeService || "-", true));
    wrap.appendChild(rbadge("preview svc", b.previewService || "-", true));
    wrap.appendChild(rbadge("promotion", b.autoPromotion ? "automatic" : "manual", true));
    wrap.appendChild(rbadge("scale-down delay", (b.scaleDownSeconds === undefined ? 30 : b.scaleDownSeconds) + "s", true));
    if (b.cutoverAt) { wrap.appendChild(rbadge("cutover at", fmtTime(b.cutoverAt), true)); }
    if (b.scaleDownAt && b.state === "ScaleDownDelay") {
      var left = Math.max(0, Math.round((new Date(b.scaleDownAt).getTime() - Date.now()) / 1000));
      wrap.appendChild(rbadge("scale-down in", left + "s", true));
    }
    s.body.appendChild(wrap);
    if (r.waitingForApproval) {
      s.body.appendChild(el("p", "muted", "Waiting for manual promotion: kubectl rolloutguard promote " + r.name));
    }
    return s.panel;
  }

  /* ---- Routing ---- */

  function rbadge(label, value, on) {
    var b = el("span", "rbadge " + (on ? "on" : "off"));
    b.appendChild(el("span", "k", label));
    b.appendChild(el("span", "v", value));
    return b;
  }

  function fmtReplicas(v) {
    return v === undefined || v === null ? "-" : String(v);
  }

  function renderTraffic(r) {
    var s = section("Traffic routing");
    var t = r.traffic || {};
    var wrap = el("div", "badges");
    if (t.mode === "gateway") {
      wrap.appendChild(rbadge("Gateway API weighted", t.httpRoute || "HTTPRoute", true));
      wrap.appendChild(rbadge("stable svc", t.stableService || "-", true));
      wrap.appendChild(rbadge("canary svc", t.canaryService || "-", true));
    } else {
      wrap.appendChild(rbadge("routing", "replica-ratio", true));
    }
    wrap.appendChild(t.headerRouting
      ? rbadge("header", t.headerName + " " + (t.headerMatchType || "Exact") + " " + t.headerValue, true)
      : rbadge("header routing", "off", false));
    wrap.appendChild(t.mirror
      ? rbadge("mirror", (t.mirrorPercent === undefined || t.mirrorPercent === null ? 100 : t.mirrorPercent) + "%", true)
      : rbadge("mirroring", "off", false));
    var rep = r.replicas || {};
    var repText = fmtReplicas(rep.stable) + " / " + fmtReplicas(rep.canary);
    if (rep.baseline !== undefined && rep.baseline !== null) { repText += " (baseline " + rep.baseline + ")"; }
    wrap.appendChild(rbadge("replicas stable/canary", repText, true));
    s.body.appendChild(wrap);
    s.body.appendChild(splitBar(r.currentWeight));
    return s.panel;
  }

  /* ---- Statistical analysis ---- */

  function statCell(grid, label, value) {
    var d = el("div");
    d.appendChild(el("div", "k", label));
    d.appendChild(el("div", "v", value === undefined || value === null || value === "" ? "-" : value));
    grid.appendChild(d);
  }

  function meter(title, right, fillPct, fillClass, markerPct, markerLabel, scaleLeft, scaleRight, diverging) {
    var m = el("div", "meter");
    var head = el("div", "meter-head");
    head.appendChild(el("span", "", title));
    head.appendChild(el("span", "", right));
    m.appendChild(head);
    var track = el("div", "meter-track" + (diverging ? " diverging" : ""));
    var fill = el("div", "meter-fill " + fillClass);
    if (diverging) {
      track.appendChild(el("div", "meter-zero"));
      if (fillPct < 0) {
        fill.style.left = (50 + fillPct) + "%";
        fill.style.width = (-fillPct) + "%";
      } else {
        fill.style.left = "50%";
        fill.style.width = fillPct + "%";
      }
    } else {
      fill.style.width = fillPct + "%";
    }
    track.appendChild(fill);
    if (markerPct !== null && markerPct !== undefined) {
      var mk = el("div", "meter-marker");
      mk.style.left = markerPct + "%";
      if (markerLabel) {
        var ml = el("span", markerPct > 70 ? "flip" : "", markerLabel);
        mk.appendChild(ml);
      }
      track.appendChild(mk);
    }
    m.appendChild(track);
    if (markerLabel) { m.classList.add("has-marker"); }
    var scale = el("div", "meter-scale");
    scale.appendChild(el("span", "", scaleLeft));
    scale.appendChild(el("span", "", scaleRight));
    m.appendChild(scale);
    return m;
  }

  function renderStats(r) {
    var s = section("Statistical canary analysis");
    var st = r.lastStatisticalAnalysis;
    if (!st) {
      s.body.appendChild(el("p", "muted", "No statistical analysis recorded for the current rollout cycle."));
      return s.panel;
    }
    var card = el("div", "stats-card tilt-card");
    var head = el("div", "stats-head");
    head.appendChild(el("span", "stats-template", st.template || "MetricTemplate"));
    head.appendChild(verdictPill(st));
    card.appendChild(head);
    var grid = el("div", "stats-grid");
    statCell(grid, "Method", st.method);
    statCell(grid, "Direction", st.direction);
    statCell(grid, "p-value", st.pValue);
    statCell(grid, "Effect size", st.effectSize);
    card.appendChild(grid);
    head.insertBefore(el("span", "stats-samples num", "n = " + (st.baselineSamples || 0) + " / " + (st.canarySamples || 0) + " (baseline / canary)"), head.lastChild);

    var meters = el("div", "meters");
    var p = parseFloat(st.pValue);
    if (!isNaN(p)) {
      // Log scale from 1 down to 1e-4 so small p-values remain visible.
      var lo = -4;
      var pos = function (v) {
        v = Math.max(1e-4, Math.min(1, v));
        return ((Math.log10(v) - lo) / (0 - lo)) * 100;
      };
      var significant = p < ALPHA_REF;
      meters.appendChild(meter("significance (log scale)", significant ? "p < \u03b1" : "p \u2265 \u03b1",
        pos(p), significant ? "sig" : "nosig", pos(ALPHA_REF), "\u03b1=" + ALPHA_REF, "1e-4", "1", false));
    }
    var eff = parseFloat(st.effectSize);
    if (!isNaN(eff)) {
      var range = st.method === "mannWhitneyU" ? 1 : 2;
      var pct = Math.max(-50, Math.min(50, (eff / range) * 50));
      meters.appendChild(meter("effect size (" + (st.method === "mannWhitneyU" ? "Cliff's \u03b4" : "Cohen's d") + ")",
        (eff > 0 ? "+" : "") + st.effectSize, pct, eff < 0 ? "neg" : "pos", null, "", "-" + range, "+" + range, true));
    }
    if (meters.childNodes.length) { card.appendChild(meters); }
    s.body.appendChild(card);
    return s.panel;
  }

  function scoreVerdictClass(v) {
    return ["Pass", "Marginal", "Fail"].indexOf(v) >= 0 ? v : "Marginal";
  }

  function renderScore(r) {
    var sc = r.lastAnalysisScore;
    if (!sc) { return null; }
    var s = section("Canary Score", "weighted multi-metric");
    var card = el("div", "stats-card score-card tilt-card");
    var head = el("div", "stats-head");
    var verdict = scoreVerdictClass(sc.verdict);
    head.appendChild(el("span", "score-value num", (sc.score || "0") + " / 100"));
    head.appendChild(el("span", "badge verdict-" + verdict, String(sc.verdict || "Unknown").toUpperCase()));
    if (sc.criticalFailure) { head.appendChild(el("span", "tag tag-crimson", "critical metric failed")); }
    card.appendChild(head);

    var score = clampWeight(parseFloat(sc.score));
    var marginal = clampWeight(sc.marginalScore);
    var pass = clampWeight(sc.passScore);
    var bar = el("div", "score-bar");
    bar.setAttribute("role", "img");
    bar.setAttribute("aria-label", "Score " + (sc.score || "0") + " of 100, marginal threshold " + marginal + ", pass threshold " + pass + ", verdict " + verdict);
    var fill = el("div", "score-fill score-" + verdict);
    fill.style.width = score + "%";
    bar.appendChild(fill);
    [[marginal, "marginal " + marginal], [pass, "pass " + pass]].forEach(function (pair) {
      var mk = el("div", "score-marker");
      mk.style.left = pair[0] + "%";
      mk.appendChild(el("span", pair[0] > 85 ? "flip" : "", pair[1]));
      bar.appendChild(mk);
    });
    card.appendChild(bar);
    var scale = el("div", "meter-scale");
    scale.appendChild(el("span", "", "0"));
    scale.appendChild(el("span", "", "100"));
    card.appendChild(scale);

    var metrics = sc.metrics || [];
    if (metrics.length) {
      var table = el("table", "conditions score-metrics");
      var thead = el("thead");
      var hr = el("tr");
      ["Metric", "Weight", "Outcome", "Contribution", "Message"].forEach(function (h) { hr.appendChild(el("th", "", h)); });
      thead.appendChild(hr);
      table.appendChild(thead);
      var tb = el("tbody");
      metrics.forEach(function (m) {
        var tr = el("tr");
        var name = el("td", "", m.name);
        if (m.critical) { name.appendChild(el("span", "tag tag-crimson", "critical")); }
        tr.appendChild(name);
        tr.appendChild(el("td", "num", m.weight));
        tr.appendChild(el("td", "", m.outcome || "-"));
        tr.appendChild(el("td", "num", (m.contribution || 0) + " / " + m.weight));
        tr.appendChild(el("td", "msg", m.message || "-"));
        tb.appendChild(tr);
      });
      table.appendChild(tb);
      var wrap = el("div", "table-wrap");
      wrap.appendChild(table);
      card.appendChild(wrap);
    }
    if (sc.evaluatedAt) { card.appendChild(el("p", "muted", "evaluated " + fmtTime(sc.evaluatedAt))); }
    s.body.appendChild(card);
    return s.panel;
  }

  /* ---- Conditions & history ---- */

  function renderConditions(r) {
    var s = section("Conditions");
    var conds = r.conditions || [];
    if (!conds.length) {
      s.body.appendChild(el("p", "muted", "No conditions reported."));
      return s.panel;
    }
    var table = el("table", "conditions");
    var thead = el("thead");
    var hr = el("tr");
    ["Type", "Status", "Reason", "Message", "Last transition"].forEach(function (h) { hr.appendChild(el("th", "", h)); });
    thead.appendChild(hr);
    table.appendChild(thead);
    var tb = el("tbody");
    conds.forEach(function (c) {
      var tr = el("tr");
      tr.appendChild(el("td", "", c.type));
      tr.appendChild(el("td", "cond-" + c.status, c.status));
      tr.appendChild(el("td", "", c.reason || "-"));
      tr.appendChild(el("td", "msg", c.message || "-"));
      tr.appendChild(el("td", "", fmtTime(c.lastTransitionTime)));
      tb.appendChild(tr);
    });
    table.appendChild(tb);
    var wrap = el("div", "table-wrap");
    wrap.appendChild(table);
    s.body.appendChild(wrap);
    return s.panel;
  }

  function renderHistory(r) {
    var hist = r.history || [];
    var s = section("Revision history", hist.length ? hist.length + (hist.length === 1 ? " revision" : " revisions") : "");
    if (!hist.length) {
      s.body.appendChild(el("p", "muted", "No completed rollout cycles yet."));
      return s.panel;
    }
    var ul = el("ul", "timeline");
    hist.forEach(function (h) {
      var li = el("li", "reveal outcome-" + h.outcome);
      var row = el("div", "row");
      row.appendChild(el("span", "", "rev " + h.revision));
      row.appendChild(el("span", "outcome", h.outcome));
      if (h.reason) { row.appendChild(el("span", "tag", h.reason)); }
      li.appendChild(row);
      li.appendChild(el("div", "img", h.previousImage ? h.previousImage + " \u2192 " + h.image : h.image));
      var when = "finished " + fmtTime(h.finishedAt) + " \u00b7 final step " + h.finalStepIndex;
      if (h.startedAt) { when = "started " + fmtTime(h.startedAt) + " \u00b7 " + when; }
      li.appendChild(el("div", "when", when));
      if (h.message) { li.appendChild(el("div", "muted", h.message)); }
      ul.appendChild(li);
    });
    s.body.appendChild(ul);
    return s.panel;
  }

  /* ---- Scroll reveal ---- */

  var revealObserver = null;
  function observeReveals(root) {
    var items = root.querySelectorAll(".reveal");
    if (reduceMotion || !("IntersectionObserver" in window)) {
      items.forEach(function (n) { n.classList.add("in"); });
      return;
    }
    if (!revealObserver) {
      revealObserver = new IntersectionObserver(function (entries) {
        entries.forEach(function (e) {
          if (e.isIntersecting) {
            e.target.classList.add("in");
            revealObserver.unobserve(e.target);
          }
        });
      }, { rootMargin: "0px 0px -6% 0px", threshold: 0.08 });
    }
    items.forEach(function (n, i) {
      n.style.transitionDelay = Math.min(i * 45, 270) + "ms";
      revealObserver.observe(n);
    });
  }

  /* ---- Pointer-tracked 3D tilt ---- */

  function bindTilt(node, maxDeg) {
    if (reduceMotion || node.dataset.tiltBound) { return; }
    node.dataset.tiltBound = "1";
    node.addEventListener("pointermove", function (e) {
      var rect = node.getBoundingClientRect();
      var px = (e.clientX - rect.left) / rect.width;
      var py = (e.clientY - rect.top) / rect.height;
      var rx = (0.5 - py) * maxDeg * 2;
      var ry = (px - 0.5) * maxDeg * 2;
      node.style.transform = "perspective(900px) rotateX(" + rx.toFixed(2) + "deg) rotateY(" + ry.toFixed(2) + "deg) translateZ(0)";
      node.style.setProperty("--mx", (px * 100).toFixed(1) + "%");
      node.style.setProperty("--my", (py * 100).toFixed(1) + "%");
      node.classList.add("is-tilting");
    });
    node.addEventListener("pointerleave", function () {
      node.style.transform = "";
      node.classList.remove("is-tilting");
    });
  }

  function bindAllTilts(root) {
    document.querySelectorAll(".kpi.tilt").forEach(function (n) { bindTilt(n, 7); });
    (root || document).querySelectorAll(".tilt-card").forEach(function (n) { bindTilt(n, 4); });
  }

  /* ---- Detail rendering ---- */

  function detailSignature(r) {
    if (!r) { return "none:" + state.selected; }
    var copy = JSON.parse(JSON.stringify(r));
    return JSON.stringify(copy);
  }

  function renderDetail(all) {
    var panel = $("detail");
    var r = null;
    all.forEach(function (x) { if (keyOf(x) === state.selected) { r = x; } });
    var sig = detailSignature(r);
    if (sig === state.detailSig) { return; }
    state.detailSig = sig;

    stopFlow();
    clear(panel);
    if (!r) {
      var emptyPanel = el("div", "panel");
      emptyPanel.appendChild(el("p", "empty", state.selected
        ? "The selected rollout " + state.selected + " no longer exists."
        : "Select a rollout to inspect its traffic flow, steps, statistical analysis, conditions, and revision history."));
      panel.appendChild(emptyPanel);
      return;
    }

    var head = el("div", "panel detail-head reveal");
    var title = el("div", "detail-title");
    var h2 = el("h2");
    h2.appendChild(el("span", "ns", r.namespace + "/"));
    h2.appendChild(document.createTextNode(r.name));
    title.appendChild(h2);
    title.appendChild(phaseBadge(r));
    head.appendChild(title);
    head.appendChild(commandChips(r));
    var dl = el("dl", "meta-grid");
    metaItem(dl, "Strategy", r.strategy === "BlueGreen" ? "Blue-Green" : "Canary", true);
    metaItem(dl, "Target Deployment", r.targetDeployment, true);
    metaItem(dl, "Canary image", r.canaryImage, true);
    metaItem(dl, "Stable image", r.stableImage, true);
    metaItem(dl, "Current weight", clampWeight(r.currentWeight) + "%", true);
    metaItem(dl, "Step started", fmtTime(r.stepStartedAt), true);
    metaItem(dl, "Failed / inconclusive", (r.failedChecks || 0) + " / " + (r.inconclusiveChecks || 0), true);
    if (r.lastAnalysisMessage) { metaItem(dl, "Last analysis", r.lastAnalysisMessage); }
    head.appendChild(dl);
    panel.appendChild(head);

    var fl = renderFlow(r);
    panel.appendChild(fl.panel);
    panel.appendChild(renderSteps(r));
    panel.appendChild(renderTraffic(r));
    var scorePanel = renderScore(r);
    if (scorePanel) { panel.appendChild(scorePanel); }
    panel.appendChild(renderStats(r));
    panel.appendChild(renderConditions(r));
    panel.appendChild(renderHistory(r));

    startFlow(fl.canvas, r);
    bindAllTilts(panel);
    observeReveals(panel);
  }

  function render() {
    var snap = state.snapshot;
    if (!snap) { return; }
    var all = snap.rollouts || [];
    renderNamespaces(snap.namespaces);
    var list = all.filter(matches);
    var s = summarize(list);
    $("kpi-total").textContent = s.total;
    $("kpi-progressing").textContent = s.progressing;
    $("kpi-waiting").textContent = s.waitingApproval;
    $("kpi-paused").textContent = s.paused;
    $("kpi-succeeded").textContent = s.succeeded;
    $("kpi-rolledback").textContent = s.rolledBack;
    renderList(list);
    renderDetail(all);
    $("updated").textContent = "snapshot " + fmtTime(snap.generatedAt);
  }

  function setConn(cls, text) {
    var c = $("conn");
    c.className = "conn " + cls;
    c.querySelector(".conn-text").textContent = text;
  }

  function applySnapshot(data) {
    try {
      state.snapshot = JSON.parse(data);
    } catch (e) {
      return;
    }
    var all = state.snapshot.rollouts || [];
    if (!state.selected && all.length) {
      state.selected = keyOf(all[0]);
    }
    render();
  }

  function connect() {
    if (!window.EventSource) {
      setConn("connecting", "Polling");
      var poll = function () {
        fetch("/api/rollouts", { cache: "no-store" })
          .then(function (res) { return res.text(); })
          .then(function (txt) { applySnapshot(txt); setConn("live", "Polling"); })
          .catch(function () { setConn("reconnecting", "Reconnecting"); });
      };
      poll();
      setInterval(poll, 3000);
      return;
    }
    var es = new EventSource("/api/events");
    es.addEventListener("rollouts", function (e) {
      setConn("live", "Live");
      applySnapshot(e.data);
    });
    es.onopen = function () { setConn("live", "Live"); };
    es.onerror = function () { setConn("reconnecting", "Reconnecting"); };
  }

  /* ---- Keyboard shortcuts ---- */

  function moveSelection(delta) {
    var list = visibleRollouts();
    if (!list.length) { return; }
    var idx = -1;
    list.forEach(function (r, i) { if (keyOf(r) === state.selected) { idx = i; } });
    idx = idx < 0 ? (delta > 0 ? 0 : list.length - 1) : Math.max(0, Math.min(list.length - 1, idx + delta));
    state.selected = keyOf(list[idx]);
    render();
    var row = document.querySelector('#rollout-rows tr[data-key="' + (window.CSS && CSS.escape ? CSS.escape(state.selected) : state.selected) + '"]');
    if (row) {
      row.focus({ preventScroll: true });
      row.scrollIntoView({ block: "nearest", behavior: reduceMotion ? "auto" : "smooth" });
    }
  }

  function clearFilters() {
    state.namespace = "";
    state.phase = "";
    state.search = "";
    $("namespace-filter").value = "";
    $("phase-filter").value = "";
    $("search").value = "";
    render();
  }

  document.addEventListener("keydown", function (e) {
    var tag = (e.target && e.target.tagName) || "";
    var typing = tag === "INPUT" || tag === "SELECT" || tag === "TEXTAREA";
    if (e.key === "Escape") {
      if (typing) { e.target.blur(); }
      clearFilters();
      return;
    }
    if (typing || e.metaKey || e.ctrlKey || e.altKey) { return; }
    if (e.key === "/") {
      e.preventDefault();
      $("search").focus();
      $("search").select();
    } else if (e.key === "ArrowDown" || e.key === "j") {
      e.preventDefault();
      moveSelection(1);
    } else if (e.key === "ArrowUp" || e.key === "k") {
      e.preventDefault();
      moveSelection(-1);
    }
  });

  /* ---- Sticky header condensation ---- */

  var topbar = $("topbar");
  var onScroll = function () {
    topbar.classList.toggle("scrolled", window.scrollY > 8);
  };
  window.addEventListener("scroll", onScroll, { passive: true });
  onScroll();

  var resizeTimer = null;
  window.addEventListener("resize", function () {
    if (resizeTimer) { clearTimeout(resizeTimer); }
    resizeTimer = setTimeout(function () {
      if (flow) {
        resizeFlow();
        if (reduceMotion) { drawFlow(0); }
      }
    }, 120);
  });

  $("namespace-filter").addEventListener("change", function (e) { state.namespace = e.target.value; render(); });
  $("phase-filter").addEventListener("change", function (e) { state.phase = e.target.value; render(); });
  $("search").addEventListener("input", function (e) { state.search = e.target.value.trim(); render(); });

  bindAllTilts(document);

  // Initial load so the page renders even before the SSE stream connects.
  fetch("/api/rollouts", { cache: "no-store" })
    .then(function (res) { return res.text(); })
    .then(applySnapshot)
    .catch(function () {});
  connect();
})();
