package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
)

// WrapEvalExpression wraps a synchronous JavaScript expression so it returns
// a JSON string envelope {"ok":true,"v":<value>} or {"ok":false,"e":<message>}.
// Undefined evaluates to JSON null.
func WrapEvalExpression(js string) string {
	expr := strings.TrimRight(js, " \t\r\n;")
	return "(function(){try{var __v=(\n" + expr +
		"\n);return JSON.stringify({ok:true,v:__v===undefined?null:__v});}" +
		"catch(__e){return JSON.stringify({ok:false,e:String(__e&&__e.message||__e)});}})()"
}

// WrapEvalBody wraps a synchronous JavaScript function body (statement list) so
// it returns the same JSON envelope as WrapEvalExpression.
func WrapEvalBody(js string) string {
	return "(function(){try{var __v=(function(){\n" + js +
		"\n})();return JSON.stringify({ok:true,v:__v===undefined?null:__v});}" +
		"catch(__e){return JSON.stringify({ok:false,e:String(__e&&__e.message||__e)});}})()"
}

// WrapAsyncEvalExpression wraps an async JavaScript expression (for engines
// supporting native async JS execution such as WKWebView callAsyncJavaScript or
// WebKit call_async_javascript_function or CDP awaitPromise:true) so it awaits
// returned Promises and resolves to the JSON envelope string.
func WrapAsyncEvalExpression(js string) string {
	expr := strings.TrimRight(js, " \t\r\n;")
	return "return (async function(){try{var __v=await (async function(){return (\n" + expr +
		"\n);})();return JSON.stringify({ok:true,v:__v===undefined?null:__v});}" +
		"catch(__e){return JSON.stringify({ok:false,e:String(__e&&__e.message||__e)});}})();"
}

// WrapAsyncEvalBody wraps an async JavaScript function body for native async
// execution engines, awaiting returned Promises and returning the JSON envelope.
func WrapAsyncEvalBody(js string) string {
	return "return (async function(){try{var __v=await (async function(){\n" + js +
		"\n})();return JSON.stringify({ok:true,v:__v===undefined?null:__v});}" +
		"catch(__e){return JSON.stringify({ok:false,e:String(__e&&__e.message||__e)});}})();"
}

// UnwrapEvalResult decodes the JSON envelope produced by WrapEvalExpression /
// WrapEvalBody / WrapAsyncEval* and returns the JSON-encoded value string
// ("null" for null/undefined) or a *EvalError.
//
// It also transparently unquotes a JSON-encoded string envelope as returned by
// WebView2 ICoreWebView2::ExecuteScript.
func UnwrapEvalResult(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "null" {
		return "", &EvalError{Message: "script failed to compile or returned no envelope"}
	}
	// WebView2 ExecuteScript JSON-encodes string return values, so our envelope
	// arrives as "\"{\\\"ok\\\":true,\\\"v\\\":42}\"". Unquote once if needed.
	if strings.HasPrefix(s, "\"") {
		var unquoted string
		if err := json.Unmarshal([]byte(s), &unquoted); err == nil {
			trimmed := strings.TrimSpace(unquoted)
			if strings.HasPrefix(trimmed, "{") {
				s = trimmed
			}
		}
	}
	var env struct {
		OK   bool            `json:"ok"`
		V    json.RawMessage `json:"v"`
		E    string          `json:"e"`
		Left bool            `json:"left"`
	}
	if err := json.Unmarshal([]byte(s), &env); err != nil {
		return "", fmt.Errorf("%w: unexpected eval payload %q: %v", ErrEvalFailed, raw, err)
	}
	if env.Left {
		return "", ErrNavigated
	}
	if !env.OK {
		return "", &EvalError{Message: env.E}
	}
	if len(env.V) == 0 {
		return "null", nil
	}
	return string(env.V), nil
}
