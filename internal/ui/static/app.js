// RolloutGuard embedded dashboard. Vanilla JS, no build step, no external resources.
// All dynamic Kubernetes strings are inserted with textContent, never by assigning HTML strings.
(function () {
  "use strict";

  var state = {
    snapshot: null,
    selected: null, // "namespace/name"
    namespace: "",
    phase: "",
    search: "",
  };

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

  function phaseClass(phase) {
    var known = ["Initializing", "Progressing", "Analyzing", "Promoting", "RollingBack", "Succeeded", "Degraded"];
    return "pill phase-" + (known.indexOf(phase) >= 0 ? phase : "Unknown");
  }

  function phaseBadge(r) {
    var wrap = el("span");
    wrap.appendChild(el("span", phaseClass(r.phase), r.phase || "Unknown"));
    if (r.paused) { wrap.appendChild(el("span", "tag tag-violet", "Paused")); }
    if (r.waitingForApproval) { wrap.appendChild(el("span", "tag tag-amber", "Approval")); }
    if (r.abort) { wrap.appendChild(el("span", "tag", "Abort")); }
    return wrap;
  }

  function verdictPill(stat) {
    var v = stat && stat.verdict ? stat.verdict : "";
    var cls = ["Pass", "Fail", "Inconclusive"].indexOf(v) >= 0 ? v : "Inconclusive";
    return el("span", "pill verdict-" + cls, v || "Unknown");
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
    ls.appendChild(document.createTextNode("Stable " + stable + "%"));
    var lc = el("span");
    lc.appendChild(el("span", "dot dot-canary"));
    lc.appendChild(document.createTextNode("Canary " + canary + "%"));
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
      if (state.selected === keyOf(r)) { tr.className = "selected"; }

      var name = el("td");
      name.appendChild(el("div", "rollout-name", r.name));
      name.appendChild(el("div", "rollout-ns", r.namespace));
      tr.appendChild(name);

      var phase = el("td");
      phase.appendChild(phaseBadge(r));
      tr.appendChild(phase);

      tr.appendChild(el("td", "mono", r.canaryImage || "-"));

      var split = el("td");
      split.appendChild(splitBar(r.currentWeight));
      tr.appendChild(split);

      var steps = (r.steps || []).length;
      var stepText = steps ? Math.min(r.currentStepIndex + 1, steps) + " / " + steps : "-";
      if (r.phase === "Succeeded") { stepText = steps + " / " + steps; }
      tr.appendChild(el("td", "", stepText));

      var stat = el("td");
      if (r.lastStatisticalAnalysis) {
        stat.appendChild(verdictPill(r.lastStatisticalAnalysis));
      } else {
        stat.appendChild(el("span", "muted", "-"));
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

  function section(title) {
    var s = el("section", "section");
    s.appendChild(el("h3", "", title));
    return s;
  }

  function metaItem(dl, label, value, mono) {
    var d = el("div");
    d.appendChild(el("dt", "", label));
    d.appendChild(el("dd", mono ? "mono" : "", value === undefined || value === null || value === "" ? "-" : value));
    dl.appendChild(d);
  }

  function renderSteps(r) {
    var s = section("Canary steps");
    var steps = r.steps || [];
    if (!steps.length) {
      s.appendChild(el("p", "muted", "No steps defined."));
      return s;
    }
    var ol = el("ol", "steps");
    steps.forEach(function (st, i) {
      var cls = "step";
      if (r.phase === "Succeeded") {
        cls += " done";
      } else if (i < r.currentStepIndex) {
        cls += " done";
      } else if (i === r.currentStepIndex) {
        cls += r.phase === "Degraded" ? " failed" : " active";
      }
      var li = el("li", cls);
      li.appendChild(el("div", "step-bar"));
      li.appendChild(el("div", "step-weight", clampWeight(st.setWeight) + "%"));
      var meta = [];
      if (st.pause) { meta.push("pause " + st.pause); }
      if (st.manualGate) { meta.push("manual gate"); }
      li.appendChild(el("div", "step-meta", meta.length ? meta.join(" \u00b7 ") : "step " + (i + 1)));
      if (st.manualGate && r.waitingForApproval && i === r.currentStepIndex) {
        li.appendChild(el("span", "tag tag-amber", "awaiting approval"));
      }
      ol.appendChild(li);
    });
    s.appendChild(ol);
    return s;
  }

  function badge(label, value, on) {
    var b = el("span", "badge" + (on ? "" : " off"));
    b.appendChild(el("b", "", label + ": "));
    b.appendChild(document.createTextNode(value));
    return b;
  }

  function renderTraffic(r) {
    var s = section("Traffic routing");
    var t = r.traffic || {};
    var wrap = el("div", "badges");
    if (t.mode === "gateway") {
      wrap.appendChild(badge("Gateway API weighted", t.httpRoute || "HTTPRoute", true));
      wrap.appendChild(badge("Stable service", t.stableService || "-", true));
      wrap.appendChild(badge("Canary service", t.canaryService || "-", true));
    } else {
      wrap.appendChild(badge("Replica-ratio splitting", "no HTTPRoute", true));
    }
    if (t.headerRouting) {
      wrap.appendChild(badge("Header routing", t.headerName + " " + (t.headerMatchType || "Exact") + " " + t.headerValue, true));
    } else {
      wrap.appendChild(badge("Header routing", "off", false));
    }
    if (t.mirror) {
      wrap.appendChild(badge("Traffic mirroring", (t.mirrorPercent === undefined || t.mirrorPercent === null ? 100 : t.mirrorPercent) + "%", true));
    } else {
      wrap.appendChild(badge("Traffic mirroring", "off", false));
    }
    var rep = r.replicas || {};
    var repText = "stable " + (rep.stable === undefined || rep.stable === null ? "-" : rep.stable) +
      " / canary " + (rep.canary === undefined || rep.canary === null ? "-" : rep.canary);
    if (rep.baseline !== undefined && rep.baseline !== null) { repText += " (baseline " + rep.baseline + ")"; }
    wrap.appendChild(badge("Replicas", repText, true));
    s.appendChild(wrap);
    s.appendChild(splitBar(r.currentWeight));
    return s;
  }

  function statCell(grid, label, value) {
    var d = el("div");
    d.appendChild(el("div", "k", label));
    d.appendChild(el("div", "v", value === undefined || value === null || value === "" ? "-" : value));
    grid.appendChild(d);
  }

  function renderStats(r) {
    var s = section("Statistical canary analysis");
    var st = r.lastStatisticalAnalysis;
    if (!st) {
      s.appendChild(el("p", "muted", "No statistical analysis recorded for the current rollout cycle."));
      return s;
    }
    var card = el("div", "stats-card");
    var head = el("div", "stats-head");
    head.appendChild(el("span", "mono", st.template || "MetricTemplate"));
    head.appendChild(verdictPill(st));
    card.appendChild(head);
    var grid = el("div", "stats-grid");
    statCell(grid, "Method", st.method);
    statCell(grid, "Direction", st.direction);
    statCell(grid, "Verdict", st.verdict);
    statCell(grid, "p-value", st.pValue);
    statCell(grid, "Effect size", st.effectSize);
    statCell(grid, "Samples (baseline / canary)", (st.baselineSamples || 0) + " / " + (st.canarySamples || 0));
    card.appendChild(grid);
    s.appendChild(card);
    return s;
  }

  function renderConditions(r) {
    var s = section("Conditions");
    var conds = r.conditions || [];
    if (!conds.length) {
      s.appendChild(el("p", "muted", "No conditions reported."));
      return s;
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
      tr.style.cursor = "default";
      tr.appendChild(el("td", "", c.type));
      tr.appendChild(el("td", "cond-" + c.status, c.status));
      tr.appendChild(el("td", "", c.reason || "-"));
      tr.appendChild(el("td", "", c.message || "-"));
      tr.appendChild(el("td", "", fmtTime(c.lastTransitionTime)));
      tb.appendChild(tr);
    });
    table.appendChild(tb);
    s.appendChild(table);
    return s;
  }

  function renderHistory(r) {
    var s = section("Revision history");
    var hist = r.history || [];
    if (!hist.length) {
      s.appendChild(el("p", "muted", "No completed rollout cycles yet."));
      return s;
    }
    var ul = el("ul", "timeline");
    hist.forEach(function (h) {
      var li = el("li", "outcome-" + h.outcome);
      var row = el("div", "row");
      row.appendChild(el("span", "", "Revision " + h.revision));
      row.appendChild(el("span", "outcome", h.outcome));
      if (h.reason) { row.appendChild(el("span", "tag", h.reason)); }
      li.appendChild(row);
      var img = h.previousImage ? h.previousImage + " \u2192 " + h.image : h.image;
      li.appendChild(el("div", "mono", img));
      var when = "Finished " + fmtTime(h.finishedAt) + " \u00b7 final step " + h.finalStepIndex;
      if (h.startedAt) { when = "Started " + fmtTime(h.startedAt) + " \u00b7 " + when; }
      li.appendChild(el("div", "muted", when));
      if (h.message) { li.appendChild(el("div", "", h.message)); }
      ul.appendChild(li);
    });
    s.appendChild(ul);
    return s;
  }

  function renderDetail(all) {
    var panel = $("detail");
    clear(panel);
    var r = null;
    all.forEach(function (x) { if (keyOf(x) === state.selected) { r = x; } });
    if (!r) {
      panel.appendChild(el("p", "empty", state.selected
        ? "The selected rollout " + state.selected + " no longer exists."
        : "Select a rollout to see its steps, traffic routing, statistical analysis, conditions, and revision history."));
      return;
    }
    var head = el("div", "detail-head");
    var title = el("div", "detail-title");
    title.appendChild(el("h2", "", r.namespace + "/" + r.name));
    title.appendChild(phaseBadge(r));
    head.appendChild(title);
    var dl = el("dl", "meta-grid");
    metaItem(dl, "Target Deployment", r.targetDeployment, true);
    metaItem(dl, "Canary image", r.canaryImage, true);
    metaItem(dl, "Stable image", r.stableImage, true);
    metaItem(dl, "Current weight", clampWeight(r.currentWeight) + "%");
    metaItem(dl, "Step started", fmtTime(r.stepStartedAt));
    metaItem(dl, "Failed / inconclusive checks", (r.failedChecks || 0) + " / " + (r.inconclusiveChecks || 0));
    if (r.lastAnalysisMessage) { metaItem(dl, "Last analysis", r.lastAnalysisMessage); }
    head.appendChild(dl);
    panel.appendChild(head);
    panel.appendChild(renderSteps(r));
    panel.appendChild(renderTraffic(r));
    panel.appendChild(renderStats(r));
    panel.appendChild(renderConditions(r));
    panel.appendChild(renderHistory(r));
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
    $("updated").textContent = "Snapshot generated " + fmtTime(snap.generatedAt);
  }

  function setConn(cls, text) {
    var c = $("conn");
    c.className = "pill conn " + cls;
    c.textContent = text;
  }

  function applySnapshot(data) {
    try {
      state.snapshot = JSON.parse(data);
    } catch (e) {
      return;
    }
    if (!state.selected && state.snapshot.rollouts && state.snapshot.rollouts.length) {
      state.selected = keyOf(state.snapshot.rollouts[0]);
    }
    render();
  }

  function connect() {
    if (!window.EventSource) {
      // Fallback for environments without SSE: poll the JSON endpoint.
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

  $("namespace-filter").addEventListener("change", function (e) { state.namespace = e.target.value; render(); });
  $("phase-filter").addEventListener("change", function (e) { state.phase = e.target.value; render(); });
  $("search").addEventListener("input", function (e) { state.search = e.target.value.trim(); render(); });

  // Initial load so the page renders even before the SSE stream connects.
  fetch("/api/rollouts", { cache: "no-store" })
    .then(function (res) { return res.text(); })
    .then(applySnapshot)
    .catch(function () {});
  connect();
})();
