// TypeScript ambient declarations for the etch-webview JavaScript bridge
// runtime injected by bridge.Bridge.InitScript (bridge/bridge.js).

declare global {
  /** Per-call options for {@link EtchWebViewBridge.invoke}. */
  interface EtchWebViewCallOptions {
    /** Optional AbortSignal to cancel waiting on the pending RPC reply. */
    readonly signal?: AbortSignal | undefined;
  }

  /**
   * Secret-authenticated bidirectional JS <-> Go bridge installed on
   * `window.__etchWebView` by etch-webview.
   */
  interface EtchWebViewBridge {
    /**
     * Invokes a Go RPC handler bound via `Bridge.Bind` / `bridge.BindFunc`
     * and resolves with its JSON-decoded return value.
     */
    invoke<Resp = unknown>(
      method: string,
      params?: unknown,
      opts?: EtchWebViewCallOptions,
    ): Promise<Resp>;

    /**
     * Emits a fire-and-forget JS -> Go event delivered to listeners registered
     * with `Bridge.On` / `bridge.OnEvent`.
     */
    emit(name: string, payload?: unknown): void;

    /**
     * Subscribes to a Go -> JS event pushed via `Bridge.Emit`.
     * Returns an idempotent unsubscribe function.
     */
    on<T = unknown>(name: string, fn: (payload: T) => void): () => void;

    /**
     * Subscribes to the next occurrence of a Go -> JS event pushed via
     * `Bridge.Emit`, then unsubscribes automatically.
     * Returns an idempotent unsubscribe function.
     */
    once<T = unknown>(name: string, fn: (payload: T) => void): () => void;

    /**
     * Registers a JavaScript handler callable from Go via `Bridge.Call` /
     * `bridge.Invoke`. Returns an idempotent unregister function.
     */
    handle<Req = unknown, Resp = unknown>(
      method: string,
      fn: (params: Req) => Resp | Promise<Resp>,
    ): () => void;

    /**
     * Internal envelope entrypoint invoked by the Go host to deliver RPC
     * replies, Go -> JS calls, and Go -> JS events.
     */
    receive(msg: unknown): void;
  }

  interface Window {
    readonly __etchWebView?: EtchWebViewBridge;
  }
}

export type { EtchWebViewBridge, EtchWebViewCallOptions };
