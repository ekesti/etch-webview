(function () {
  "use strict";

  var bridge = window.__etchWebView;
  var logEl = document.getElementById("log");
  var counterEl = document.getElementById("counter-val");
  var accentEl = document.getElementById("accent-val");
  var pingEl = document.getElementById("ping-val");
  var lines = [];
  var pings = 0;

  function appendLog(msg) {
    var ts = new Date().toLocaleTimeString();
    lines.unshift("[" + ts + "] " + msg);
    if (lines.length > 25) lines.length = 25;
    logEl.textContent = lines.join("\n");
  }

  if (!bridge) {
    appendLog("Bridge unavailable (open inside Etch WebView).");
    return;
  }

  // Register a JS handler callable directly from Go via bridge.Invoke!
  bridge.handle("ping", function (payload) {
    pings += 1;
    pingEl.textContent = String(pings);
    var note = payload && payload.note ? payload.note : "ping";
    appendLog("Go invoked JS ping(" + JSON.stringify(note) + ")");
    return { ok: true, count: pings, title: document.title };
  });

  // Listen for Go -> JS theme events from bridge.Emit!
  bridge.on("accent", function (ev) {
    if (!ev || !ev.color) return;
    document.documentElement.style.setProperty("--accent", ev.color);
    accentEl.textContent = ev.color;
    appendLog("Go emitted accent=" + ev.color);
  });

  document.getElementById("btn-greet").addEventListener("click", function () {
    bridge
      .invoke("greet", { name: "Etch Developer" })
      .then(function (resp) {
        appendLog("Go greet -> " + resp.message + " (" + resp.engine + ")");
      })
      .catch(function (err) {
        appendLog("greet error: " + err.message);
      });
  });

  document.getElementById("btn-inc").addEventListener("click", function () {
    bridge
      .invoke("increment", { delta: 1 })
      .then(function (resp) {
        counterEl.textContent = String(resp.value);
        appendLog("Go increment -> counter=" + resp.value);
      })
      .catch(function (err) {
        appendLog("increment error: " + err.message);
      });
  });

  document.getElementById("btn-emit").addEventListener("click", function () {
    bridge.emit("telemetry", { action: "button-click", at: Date.now() });
    appendLog("Emitted JS -> Go event 'telemetry'");
  });

  appendLog("Bridge ready on origin " + window.location.origin);
})();
