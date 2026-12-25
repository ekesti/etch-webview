(function (cfg) {
  "use strict";
  if (typeof window === "undefined" || window.__etchWebView) {
    return;
  }

  var secret = cfg && typeof cfg.secret === "string" ? cfg.secret : "";
  var pending = new Map();
  var listeners = new Map();
  var handlers = new Map();
  var seq = 0;

  function post(obj) {
    var msg = secret + ":" + JSON.stringify(obj);
    if (
      window.webkit &&
      window.webkit.messageHandlers &&
      window.webkit.messageHandlers.etch &&
      typeof window.webkit.messageHandlers.etch.postMessage === "function"
    ) {
      window.webkit.messageHandlers.etch.postMessage(msg);
      return;
    }
    if (
      window.chrome &&
      window.chrome.webview &&
      typeof window.chrome.webview.postMessage === "function"
    ) {
      window.chrome.webview.postMessage(msg);
      return;
    }
    if (typeof window.__etchPostMessage === "function") {
      window.__etchPostMessage(msg);
      return;
    }
    throw new Error("etch-webview: native message transport unavailable");
  }

  function invoke(method, params, opts) {
    if (typeof method !== "string" || method.length === 0) {
      return Promise.reject(new TypeError("etch-webview: method must be a non-empty string"));
    }
    var signal = opts && opts.signal ? opts.signal : null;
    if (signal && signal.aborted) {
      return Promise.reject(signal.reason !== undefined ? signal.reason : new Error("etch-webview: call aborted"));
    }
    var id = ++seq;
    return new Promise(function (resolve, reject) {
      var cleanup = null;
      if (signal) {
        var onAbort = function () {
          pending.delete(id);
          reject(signal.reason !== undefined ? signal.reason : new Error("etch-webview: call aborted"));
        };
        signal.addEventListener("abort", onAbort, { once: true });
        cleanup = function () {
          signal.removeEventListener("abort", onAbort);
        };
      }
      pending.set(id, { resolve: resolve, reject: reject, cleanup: cleanup });
      try {
        post({ t: "call", id: id, m: method, p: params === undefined ? null : params });
      } catch (err) {
        pending.delete(id);
        if (cleanup) cleanup();
        reject(err);
      }
    });
  }

  function emit(name, payload) {
    if (typeof name !== "string" || name.length === 0) {
      throw new TypeError("etch-webview: event name must be a non-empty string");
    }
    post({ t: "event", n: name, p: payload === undefined ? null : payload });
  }

  function on(name, fn) {
    if (typeof name !== "string" || name.length === 0) {
      throw new TypeError("etch-webview: event name must be a non-empty string");
    }
    if (typeof fn !== "function") {
      throw new TypeError("etch-webview: listener must be a function");
    }
    var set = listeners.get(name);
    if (!set) {
      set = new Set();
      listeners.set(name, set);
    }
    set.add(fn);
    return function () {
      if (set.delete(fn) && set.size === 0 && listeners.get(name) === set) {
        listeners.delete(name);
      }
    };
  }

  function once(name, fn) {
    if (typeof fn !== "function") {
      throw new TypeError("etch-webview: listener must be a function");
    }
    var off = on(name, function (payload) {
      off();
      fn(payload);
    });
    return off;
  }

  function handle(method, fn) {
    if (typeof method !== "string" || method.length === 0) {
      throw new TypeError("etch-webview: method must be a non-empty string");
    }
    if (typeof fn !== "function") {
      handlers.delete(method);
      return function () {};
    }
    handlers.set(method, fn);
    return function () {
      if (handlers.get(method) === fn) {
        handlers.delete(method);
      }
    };
  }

  function dispatchOne(msg) {
    if (!msg || typeof msg !== "object") {
      return;
    }
    if (msg.t === "reply") {
      var entry = pending.get(msg.id);
      if (!entry) {
        return;
      }
      pending.delete(msg.id);
      if (entry.cleanup) {
        entry.cleanup();
      }
      if (msg.ok === false || (typeof msg.e === "string" && msg.e.length > 0)) {
        entry.reject(new Error(msg.e || "etch-webview: rpc call failed"));
      } else {
        entry.resolve(msg.r);
      }
      return;
    }
    if (msg.t === "event") {
      var set = listeners.get(msg.n);
      if (!set || set.size === 0) {
        return;
      }
      var snapshot = Array.from(set);
      for (var i = 0; i < snapshot.length; i++) {
        try {
          snapshot[i](msg.r);
        } catch (err) {
          setTimeout(function (e) {
            throw e;
          }, 0, err);
        }
      }
      return;
    }
    if (msg.t === "call") {
      var fn = handlers.get(msg.m);
      if (!fn) {
        try {
          post({ t: "reply", id: msg.id, ok: false, e: "unknown js method: " + String(msg.m) });
        } catch (_) {}
        return;
      }
      Promise.resolve()
        .then(function () {
          return fn(msg.p);
        })
        .then(
          function (res) {
            try {
              post({ t: "reply", id: msg.id, ok: true, r: res === undefined ? null : res });
            } catch (_) {}
          },
          function (err) {
            var errMsg = err && err.message ? String(err.message) : String(err);
            try {
              post({ t: "reply", id: msg.id, ok: false, e: errMsg || "js handler error" });
            } catch (_) {}
          }
        );
    }
  }

  function receive(msg) {
    if (Array.isArray(msg)) {
      for (var i = 0; i < msg.length; i++) {
        dispatchOne(msg[i]);
      }
      return;
    }
    dispatchOne(msg);
  }

  window.addEventListener("pageshow", function (ev) {
    if (!ev || !ev.persisted || pending.size === 0) {
      return;
    }
    var stale = Array.from(pending.values());
    pending.clear();
    for (var i = 0; i < stale.length; i++) {
      if (stale[i].cleanup) stale[i].cleanup();
      stale[i].reject(new Error("etch-webview: page restored from bfcache before call completed"));
    }
  });

  var api = Object.freeze({
    invoke: invoke,
    emit: emit,
    on: on,
    once: once,
    handle: handle,
    receive: receive
  });

  try {
    Object.defineProperty(window, "__etchWebView", {
      value: api,
      writable: false,
      configurable: false,
      enumerable: true
    });
  } catch (_) {
    window.__etchWebView = api;
  }
})
