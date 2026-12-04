package watcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"
)

/*
The detect sandbox.

A watcher's detect function is code the owner approved by digest, but it may
have been written by an agent, and it reads what a web page put in front of
it. So it runs with nothing:

  - a fresh goja runtime per call, sharing nothing with testscript: there is
    no atr.* library, so no atr.eval, click, fill, navigate or secrets;
  - no host bindings at all except the frozen watch.* object below, whose
    functions are pure (they compute over their arguments) or append to a
    bounded log;
  - goja itself has no require, fetch, XMLHttpRequest, timers, process or
    file access, and eval and the Function constructors are removed, so the
    script cannot even compile code it built from page text;
  - inputs go in as JSON and the answer comes out as JSON, so no Go value
    crosses the boundary;
  - the call is interrupted after Limits.Timeout, and inputs and outputs are
    bounded.

goja interruption is cooperative: it lands between JavaScript steps, not
inside one Go call. So the host helpers stop their own loops once the time is
up and cap how much they convert, the answer is walked in JavaScript (which
can be interrupted) for depth and size before it is turned into JSON, and the
builtins that make one huge string in a single step (repeat, padStart,
padEnd) are capped. Memory is still not strictly bounded: a loop that doubles
a string reaches a gigabyte in thirty steps, inside the time limit. Approval
is what stands between a page and such code; the limits are for mistakes.
*/

// Limits bound one detect call.
type Limits struct {
	Timeout       time.Duration
	MaxInput      int
	MaxEvents     int
	MaxEventBytes int
	MaxLogs       int
}

// DefaultLimits are used when a field is zero.
var DefaultLimits = Limits{
	Timeout:       250 * time.Millisecond,
	MaxInput:      512 << 10,
	MaxEvents:     20,
	MaxEventBytes: 4 << 10,
	MaxLogs:       20,
}

// Emitted is one event a detect call raised.
type Emitted struct {
	// Key, if set, makes the event's ID deterministic, so the same message
	// seen again (after a daemon restart, say) is the same event.
	Key     string         `json:"key,omitempty"`
	Subject string         `json:"subject,omitempty"`
	Data    map[string]any `json:"data"`
}

// Output is what a detect call produced.
type Output struct {
	Events []Emitted
	Logs   []string
}

// ErrDetect wraps a failure inside the script.
var ErrDetect = errors.New("detect failed")

// prelude removes what lets a script compile new code at run time.
const prelude = `(function () {
  var protos = [Function.prototype,
    Object.getPrototypeOf(function* () {})];
  try { protos.push(Object.getPrototypeOf(async function () {})); } catch (e) {}
  for (var i = 0; i < protos.length; i++) {
    Object.defineProperty(protos[i], "constructor", {value: undefined, writable: false, configurable: false});
  }
})();
(function () {
  var cap = 1 << 20;
  var S = String.prototype, repeat = S.repeat, padStart = S.padStart, padEnd = S.padEnd;
  var tooLong = function () { throw new RangeError("string over " + cap + " characters"); };
  Object.defineProperty(S, "repeat", {value: function (n) {
    if (String(this).length * Number(n) > cap) tooLong();
    return repeat.call(this, n);
  }, writable: false, configurable: false});
  Object.defineProperty(S, "padStart", {value: function (n, f) {
    if (Number(n) > cap) tooLong();
    return padStart.call(this, n, f);
  }, writable: false, configurable: false});
  Object.defineProperty(S, "padEnd", {value: function (n, f) {
    if (Number(n) > cap) tooLong();
    return padEnd.call(this, n, f);
  }, writable: false, configurable: false});
})();
delete globalThis.eval;
delete globalThis.Function;
`

// checker walks detect's answer before it is turned into JSON, which
// happens in one Go call that cannot be interrupted and slows down with the
// square of the depth. It is made before the script runs, so the script
// cannot replace what it uses.
const checker = `(function () {
  var keys = Object.keys;
  return function (v) {
    var n = 0;
    function walk(x, d) {
      if (d > 32) throw new RangeError("detect's answer is nested more than 32 deep");
      if (++n > 100000) throw new RangeError("detect's answer has more than 100000 values");
      if (typeof x === "string" && x.length > (1 << 20)) throw new RangeError("detect's answer has a string over 1 MiB");
      if (x !== null && typeof x === "object") {
        var ks = keys(x);
        for (var i = 0; i < ks.length; i++) walk(x[ks[i]], d + 1);
      }
    }
    walk(v, 0);
  };
})()`

// Detect runs source's detect(prev, snapshot). prev is nil on a watcher's
// first reading.
func Detect(ctx context.Context, source string, prev, snapshot json.RawMessage, lim Limits) (Output, error) {
	lim = withDefaults(lim)
	if len(prev) > lim.MaxInput || len(snapshot) > lim.MaxInput {
		return Output{}, fmt.Errorf("%w: input over %d bytes", ErrDetect, lim.MaxInput)
	}
	if len(prev) == 0 {
		prev = json.RawMessage("null")
	}
	if len(snapshot) == 0 {
		snapshot = json.RawMessage("null")
	}

	vm := goja.New()
	ctx, cancel := context.WithTimeout(ctx, lim.Timeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { vm.Interrupt("detect timed out") })
	defer stop()

	var out Output
	parse, ok := goja.AssertFunction(vm.Get("JSON").ToObject(vm).Get("parse"))
	if !ok {
		return Output{}, fmt.Errorf("%w: no JSON.parse", ErrDetect)
	}
	stringify, ok := goja.AssertFunction(vm.Get("JSON").ToObject(vm).Get("stringify"))
	if !ok {
		return Output{}, fmt.Errorf("%w: no JSON.stringify", ErrDetect)
	}
	if err := installWatch(ctx, vm, &out, lim); err != nil {
		return Output{}, err
	}
	if _, err := vm.RunString(prelude); err != nil {
		return Output{}, fmt.Errorf("%w: sealing runtime: %v", ErrDetect, err)
	}
	checkV, err := vm.RunString(checker)
	if err != nil {
		return Output{}, fmt.Errorf("%w: sealing runtime: %v", ErrDetect, err)
	}
	check, ok := goja.AssertFunction(checkV)
	if !ok {
		return Output{}, fmt.Errorf("%w: no checker", ErrDetect)
	}

	program, err := goja.Compile("detect.js", source, true)
	if err != nil {
		return Output{}, fmt.Errorf("%w: does not parse: %v", ErrDetect, err)
	}
	if _, err := vm.RunProgram(program); err != nil {
		return Output{}, scriptError(err)
	}
	fn, ok := goja.AssertFunction(vm.Get("detect"))
	if !ok {
		return Output{}, fmt.Errorf("%w: the script does not define function detect(prev, snapshot)", ErrDetect)
	}
	prevV, err := parse(goja.Undefined(), vm.ToValue(string(prev)))
	if err != nil {
		return Output{}, fmt.Errorf("%w: prev: %v", ErrDetect, err)
	}
	snapV, err := parse(goja.Undefined(), vm.ToValue(string(snapshot)))
	if err != nil {
		return Output{}, fmt.Errorf("%w: snapshot: %v", ErrDetect, err)
	}
	res, err := fn(goja.Undefined(), prevV, snapV)
	if err != nil {
		return Output{}, scriptError(err)
	}
	if res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return out, nil
	}
	if _, err := check(goja.Undefined(), res); err != nil {
		return Output{}, scriptError(err)
	}
	js, err := stringify(goja.Undefined(), res)
	if err != nil {
		return Output{}, scriptError(err)
	}
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(js.String()), &raw); err != nil {
		return Output{}, fmt.Errorf("%w: detect must return an array of events", ErrDetect)
	}
	if len(raw) > lim.MaxEvents {
		// Keep the first ones rather than fail: failing would leave prev
		// where it was, and the same flood would come back on every reading.
		out.Logs = append(out.Logs, fmt.Sprintf("%d events in one reading; kept the first %d", len(raw), lim.MaxEvents))
		raw = raw[:lim.MaxEvents]
	}
	for i, r := range raw {
		if len(r) > lim.MaxEventBytes {
			return Output{}, fmt.Errorf("%w: event %d is over %d bytes", ErrDetect, i, lim.MaxEventBytes)
		}
		var e Emitted
		dec := json.NewDecoder(strings.NewReader(string(r)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			return Output{}, fmt.Errorf("%w: event %d must be {key?, subject?, data}: %v", ErrDetect, i, err)
		}
		if e.Data == nil {
			e.Data = map[string]any{}
		}
		out.Events = append(out.Events, e)
	}
	return out, nil
}

func withDefaults(l Limits) Limits {
	d := DefaultLimits
	if l.Timeout > 0 {
		d.Timeout = l.Timeout
	}
	if l.MaxInput > 0 {
		d.MaxInput = l.MaxInput
	}
	if l.MaxEvents > 0 {
		d.MaxEvents = l.MaxEvents
	}
	if l.MaxEventBytes > 0 {
		d.MaxEventBytes = l.MaxEventBytes
	}
	if l.MaxLogs > 0 {
		d.MaxLogs = l.MaxLogs
	}
	return d
}

func scriptError(err error) error {
	var interrupted *goja.InterruptedError
	if errors.As(err, &interrupted) {
		return fmt.Errorf("%w: timed out", ErrDetect)
	}
	msg := clip(err.Error(), 300)
	return fmt.Errorf("%w: %s", ErrDetect, msg)
}

// installWatch binds the watch.* library: pure helpers and a bounded log.
func installWatch(ctx context.Context, vm *goja.Runtime, out *Output, lim Limits) error {
	w := vm.NewObject()
	set := func(name string, fn func(goja.FunctionCall) goja.Value) error {
		return w.Set(name, fn)
	}

	// watch.newItems(prev, cur, key) returns the items of cur whose key
	// field was not in prev. key may be a field name or an array of names,
	// joined.
	//
	// Its loops stop once the time is up (the interrupt then lands as soon
	// as it returns), and items compared whole, without a key, may add up to
	// at most twice the input limit.
	if err := set("newItems", func(c goja.FunctionCall) goja.Value {
		budget := 2 * lim.MaxInput
		keyOf := keyFunc(vm, c.Argument(2), func(n int) {
			if budget -= n; budget < 0 {
				panic(vm.NewTypeError("watch.newItems: the items are too large to compare whole; pass a key"))
			}
		})
		seen := map[string]bool{}
		forEach(ctx, vm, c.Argument(0), func(v goja.Value) { seen[keyOf(v)] = true })
		var fresh []any
		forEach(ctx, vm, c.Argument(1), func(v goja.Value) {
			if k := keyOf(v); !seen[k] {
				seen[k] = true
				fresh = append(fresh, v)
			}
		})
		if fresh == nil {
			fresh = []any{}
		}
		return vm.ToValue(fresh)
	}); err != nil {
		return err
	}

	// watch.text(s, max) collapses whitespace and cuts to max characters.
	if err := set("text", func(c goja.FunctionCall) goja.Value {
		v := c.Argument(0)
		if goja.IsUndefined(v) || goja.IsNull(v) {
			return vm.ToValue("")
		}
		s := strings.Join(strings.Fields(v.String()), " ")
		n := int(c.Argument(1).ToInteger())
		if n <= 0 || n > maxTextLen {
			n = 200
		}
		if utf8.RuneCountInString(s) > n {
			r := []rune(s)
			s = string(r[:n]) + "…"
		}
		return vm.ToValue(s)
	}); err != nil {
		return err
	}

	// watch.log(...) records a line for `atr watch status`; it reaches no
	// model and no file.
	if err := set("log", func(c goja.FunctionCall) goja.Value {
		if len(out.Logs) >= lim.MaxLogs {
			return goja.Undefined()
		}
		parts := make([]string, 0, len(c.Arguments))
		for _, a := range c.Arguments {
			parts = append(parts, a.String())
		}
		line := clip(strings.Join(parts, " "), 300)
		out.Logs = append(out.Logs, line)
		return goja.Undefined()
	}); err != nil {
		return err
	}

	if err := vm.Set("watch", w); err != nil {
		return err
	}
	_, err := vm.RunString(`Object.freeze(watch);`)
	return err
}

func forEach(ctx context.Context, vm *goja.Runtime, list goja.Value, fn func(goja.Value)) {
	if list == nil || goja.IsUndefined(list) || goja.IsNull(list) {
		return
	}
	obj := list.ToObject(vm)
	n := int(obj.Get("length").ToInteger())
	for i := 0; i < n && i < 10000; i++ {
		if ctx.Err() != nil {
			return // out of time: the interrupt lands when this returns
		}
		fn(obj.Get(fmt.Sprint(i)))
	}
}

// clip cuts s to at most n bytes without splitting a character.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func keyFunc(vm *goja.Runtime, key goja.Value, spend func(int)) func(goja.Value) string {
	var fields []string
	if key != nil && !goja.IsUndefined(key) && !goja.IsNull(key) {
		if obj, ok := key.(*goja.Object); ok && obj.ClassName() == "Array" {
			forEach(context.Background(), vm, key, func(v goja.Value) { fields = append(fields, v.String()) })
		} else {
			fields = []string{key.String()}
		}
	}
	return func(v goja.Value) string {
		if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
			return ""
		}
		obj, ok := v.(*goja.Object)
		if !ok {
			return v.String()
		}
		if len(fields) == 0 {
			b, _ := json.Marshal(obj.Export())
			spend(len(b))
			return string(b)
		}
		parts := make([]string, len(fields))
		for i, f := range fields {
			if fv := obj.Get(f); fv != nil && !goja.IsUndefined(fv) && !goja.IsNull(fv) {
				parts[i] = fv.String()
			}
		}
		return strings.Join(parts, "\x00")
	}
}
