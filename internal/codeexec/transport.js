(() => {
  "use strict";
  const ownKeys = Reflect.ownKeys;
  const descriptor = Object.getOwnPropertyDescriptor;
  const owns = Object.prototype.hasOwnProperty;
  const prototype = Object.getPrototypeOf;
  const objectPrototype = Object.prototype;
  const arrayPrototype = Array.prototype;
  const isArray = Array.isArray;
  const parse = JSON.parse;
  const stringify = JSON.stringify;
  const finite = Number.isFinite;
  const freeze = Object.freeze;
  const define = Object.defineProperty;
  const create = Object.create;
  const call = Function.prototype.call.bind(Function.prototype.call);
  const charCode = String.prototype.charCodeAt;
  const slice = String.prototype.slice;
  const join = Array.prototype.join;
  const SetType = Set;
  const has = Set.prototype.has;
  const add = Set.prototype.add;
  const remove = Set.prototype.delete;
  const ErrorType = TypeError;
  function data(target, key, value, enumerable = false) {
    const d = create(null);
    d.value = value;
    d.enumerable = enumerable;
    define(target, key, d);
  }
  const byteFailures = new WeakSet();
  const weakAdd = WeakSet.prototype.add;
  const weakHas = WeakSet.prototype.has;
  function isByteLimitError(error) { return call(weakHas, byteFailures, error); }
  function refuse(reason) {
    const error = new ErrorType("unsupported or over-limit transport value");
    data(error, "code", "INVALID_VALUE");
    if (reason === "bytes") {
      data(error, "reason", "bytes");
      call(weakAdd, byteFailures, error);
    }
    throw error;
  }
  return trusted => {
    const limits = freeze({ Bytes: trusted.Bytes, Depth: trusted.Depth,
      Nodes: trusted.Nodes, Properties: trusted.Properties, Items: trusted.Items, Work: trusted.Work });
    const names = ["Bytes", "Depth", "Nodes", "Properties", "Items", "Work"];
    for (let i = 0; i < names.length; i++) {
      const key = names[i];
      if (!finite(limits[key]) || limits[key] <= 0 || limits[key] % 1 !== 0) refuse();
    }
    function encode(value) {
      let bytes = 0, nodes = 0, work = 0, count = 0;
      const chunks = create(null);
      const ancestors = new SetType();
      function charge(n) {
        if (n > limits.Work - work) refuse();
        work += n;
      }
      // Retain at most one small scratch string; chunk count scales with bytes,
      // not UTF-16 units. All storage is private and has a null prototype.
      let buffer = "";
      const chunkBytes = 4096;
      function reserve(size) {
        if (size > limits.Bytes - bytes) refuse("bytes");
        bytes += size;
      }
      function flush() {
        if (buffer.length) { chunks[count++] = buffer; buffer = ""; }
      }
      // Every fragment was byte-checked before its construction/append. Flushing
      // only retains that already-charged string; it creates no encoded bytes.
      function append(fragment) {
        if (buffer.length + fragment.length > chunkBytes) flush();
        buffer += fragment;
      }
      function emit(fragment, size) {
        reserve(size);
        append(fragment);
      }
      function quote(text) {
        emit('"', 1);
        charge(text.length);
        let start = 0, runBytes = 0;
        function run(end) {
          if (end > start) {
            reserve(runBytes);
            append(call(slice, text, start, end));
          }
          start = end; runBytes = 0;
        }
        for (let i = 0; i < text.length; i++) {
          const c = call(charCode, text, i);
          let size, units = 1;
          if (c >= 0xd800 && c <= 0xdbff) {
            const low = call(charCode, text, i + 1);
            if (!(low >= 0xdc00 && low <= 0xdfff)) refuse();
            size = 4; units = 2;
          } else if (c >= 0xdc00 && c <= 0xdfff) {
            refuse();
          } else if (c === 34 || c === 92) {
            run(i);
            reserve(2);
            append('\\' + call(slice, text, i, i + 1));
            start = i + 1;
            continue;
          } else if (c < 32) {
            run(i);
            reserve(6);
            const digits = "0123456789abcdef";
            append('\\u00' + digits[c >> 4] + digits[c & 15]);
            start = i + 1;
            continue;
          } else {
            size = c < 128 ? 1 : c < 2048 ? 2 : 3;
          }
          if (runBytes + size > chunkBytes) run(i);
          runBytes += size;
          i += units - 1;
        }
        run(text.length);
        emit('"', 1);
      }
      function visit(v, depth) {
        charge(1);
        if (++nodes > limits.Nodes || depth > limits.Depth) refuse();
        if (v === null) { emit("null", 4); return; }
        switch (typeof v) {
          case "string": quote(v); return;
          case "boolean": emit(v ? "true" : "false", v ? 4 : 5); return;
          case "number": {
            if (!finite(v)) refuse();
            const text = v === 0 && 1 / v === -Infinity ? "-0" : stringify(v);
            emit(text, text.length); return;
          }
          case "object": break;
          default: refuse();
        }
        const array = isArray(v), proto = prototype(v);
        if (array ? proto !== arrayPrototype : proto !== objectPrototype && proto !== null) refuse();
        // Validate visible own fields, not hidden internal slots. Deliberately
        // reprototyped exotics can project to records; this is not brand detection.
        if (call(has, ancestors, v)) refuse();
        call(add, ancestors, v);
        const keys = ownKeys(v);
        if (array) {
          const length = descriptor(v, "length");
          if (!length || !call(owns, length, "value") || length.enumerable ||
              length.value > limits.Items || keys.length !== length.value + 1) refuse();
          emit("[", 1);
          for (let i = 0; i < keys.length; i++) {
            const key = keys[i];
            if (typeof key !== "string") refuse();
            charge(1 + key.length);
            if (key === "length") continue;
            // Dense canonical indices only: the descriptor walk below reads every index.
            const index = +key;
            if (index % 1 !== 0 || index < 0 || index >= length.value || stringify(index) !== key) refuse();
          }
          for (let i = 0; i < length.value; i++) {
            const d = descriptor(v, stringify(i));
            if (!d || !call(owns, d, "value") || !d.enumerable) refuse();
            if (i) emit(",", 1);
            visit(d.value, depth + 1);
          }
          emit("]", 1);
        } else {
          if (keys.length > limits.Properties) refuse();
          emit("{", 1);
          for (let i = 0; i < keys.length; i++) {
            charge(1);
            const key = keys[i];
            if (typeof key !== "string") refuse();
            const d = descriptor(v, key);
            if (!d || !call(owns, d, "value") || !d.enumerable) refuse();
            if (i) emit(",", 1);
            quote(key); emit(":", 1); visit(d.value, depth + 1);
          }
          emit("}", 1);
        }
        call(remove, ancestors, v);
      }
      visit(value, 1);
      flush();
      chunks.length = count;
      return call(join, chunks, "");
    }
    // Only verified, host-supplied encoded strings belong here, not model source.
    function parseFrozen(text) {
      if (typeof text !== "string") refuse();
      const value = parse(text);
      function deep(v) {
        if (v === null || typeof v !== "object") return v;
        const keys = ownKeys(v);
        for (let i = 0; i < keys.length; i++) {
          const d = descriptor(v, keys[i]);
          deep(d.value);
        }
        return freeze(v);
      }
      return deep(value);
    }
    return freeze({ encode, parseFrozen, isByteLimitError });
  };
})()
