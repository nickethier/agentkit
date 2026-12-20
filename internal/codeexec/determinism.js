// The AgentMode determinism prelude. It evaluates to a function of the PRNG
// seed (four uint32 words) that makes everything a script can observe a
// function of the manifest and the journaled deliveries:
//
// - Date reads the virtual clock through a host hook it captures and
//   removes from the global object, and never the host time zone. The
//   replacement closes over the native constructor and never exposes it.
// - Math.random is sfc32 seeded from the manifest.
// - WeakRef and FinalizationRegistry, which expose garbage collection
//   timing, are removed.
(seed) => {
  "use strict";
  const now = __now;
  delete globalThis.__now;

  const NativeDate = Date;
  const proto = NativeDate.prototype;
  const apply = Reflect.apply;
  const construct = Reflect.construct;
  const define = Object.defineProperty;
  const nativeUTC = NativeDate.UTC;
  const nativeParse = NativeDate.parse;
  const toPrimitiveKey = Symbol.toPrimitive;
  const nativeTest = RegExp.prototype.exec;
  const native = {};
  for (const name of Object.getOwnPropertyNames(proto)) {
    if (name !== "constructor") native[name] = proto[name];
  }
  const time = (d) => apply(native.getTime, d, []);
  const utc = (d, name) => apply(native[name], d, []);

  // isDate reports whether v is a real Date; getTime throws otherwise.
  const isDate = (v) => {
    try { time(v); return true; } catch { return false; }
  };

  // An ISO 8601 date-time string: an expanded or four-digit year, an
  // optional month and day, an optional time, an optional offset.
  const iso = /^(?:[+-]\d{6}|\d{4})(?:-\d{2}(?:-\d{2})?)?(T\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?)?(Z|[+-]\d{2}:\d{2})?$/;

  // parseUTC is Date.parse without the host zone. An ISO date-time without
  // an offset is read as UTC; ISO dates already are. Any other string is
  // read with a leading UTC designator, which the native parser applies
  // unless the string names its own zone later on. (A trailing designator
  // would override a zone the string names.) Strings the native parser
  // cannot read that way are NaN.
  const parseUTC = (s) => {
    const m = apply(nativeTest, iso, [s]);
    if (m !== null) return nativeParse(m[1] !== undefined && m[2] === undefined ? s + "Z" : s);
    return nativeParse("UTC " + s);
  };

  // toPrimitive converts a non-Date argument the way the Date constructor
  // does: Symbol.toPrimitive with hint "default", else valueOf then
  // toString.
  const toPrimitive = (v) => {
    if ((typeof v !== "object" && typeof v !== "function") || v === null) return v;
    const exotic = v[toPrimitiveKey];
    if (exotic !== undefined && exotic !== null) {
      if (typeof exotic !== "function") throw new TypeError("Symbol.toPrimitive is not a function");
      const r = apply(exotic, v, ["default"]);
      if ((typeof r === "object" && r !== null) || typeof r === "function") throw new TypeError("cannot convert object to primitive value");
      return r;
    }
    for (const name of ["valueOf", "toString"]) {
      const f = v[name];
      if (typeof f === "function") {
        const r = apply(f, v, []);
        if ((typeof r !== "object" || r === null) && typeof r !== "function") return r;
      }
    }
    throw new TypeError("cannot convert object to primitive value");
  };

  // timeValue is the time value the Date constructor builds from args,
  // read in UTC.
  const timeValue = (args) => {
    if (args.length === 0) return now();
    if (args.length === 1) {
      const v = args[0];
      if (isDate(v)) return time(v);
      const p = toPrimitive(v);
      return typeof p === "string" ? parseUTC(p) : +p;
    }
    return apply(nativeUTC, undefined, args);
  };

  const days = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
  const months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
  const pad = (n, width) => {
    let s = "" + n;
    while (s.length < width) s = "0" + s;
    return s;
  };
  const year = (y) => (y < 0 ? "-" + pad(-y, 4) : pad(y, 4));
  const valid = (d) => {
    const t = time(d);
    return t === t;
  };
  const dateString = (d) =>
    days[utc(d, "getUTCDay")] + " " + months[utc(d, "getUTCMonth")] + " " +
    pad(utc(d, "getUTCDate"), 2) + " " + year(utc(d, "getUTCFullYear"));
  const timeString = (d) =>
    pad(utc(d, "getUTCHours"), 2) + ":" + pad(utc(d, "getUTCMinutes"), 2) + ":" +
    pad(utc(d, "getUTCSeconds"), 2) + " GMT+0000";
  const localeDate = (d) =>
    pad(utc(d, "getUTCMonth") + 1, 2) + "/" + pad(utc(d, "getUTCDate"), 2) + "/" + year(utc(d, "getUTCFullYear"));
  const localeTime = (d) => {
    const h = utc(d, "getUTCHours");
    return pad(h % 12 === 0 ? 12 : h % 12, 2) + ":" + pad(utc(d, "getUTCMinutes"), 2) + ":" +
      pad(utc(d, "getUTCSeconds"), 2) + (h < 12 ? " AM" : " PM");
  };
  // formatter wraps a UTC rendering with the native Date check and the
  // "Invalid Date" of an invalid time value.
  const formatter = (render) => function () {
    return valid(this) ? render(this) : "Invalid Date";
  };

  // The Date replacement. Called as a function it returns the virtual now as
  // a string; constructed, with new.target, so subclasses and
  // Reflect.construct take the same paths.
  const VirtualDate = function Date(...args) {
    if (new.target === undefined) {
      const d = construct(NativeDate, [now()]);
      return dateString(d) + " " + timeString(d);
    }
    return construct(NativeDate, [timeValue(args)], new.target);
  };
  define(VirtualDate, "length", { value: 7 });
  define(VirtualDate, "prototype", { value: proto, writable: false, enumerable: false, configurable: false });
  const statics = {
    now: () => now(),
    parse: (s) => parseUTC(`${s}`),
    UTC: nativeUTC,
  };
  for (const name of Object.keys(statics)) {
    define(VirtualDate, name, { value: statics[name], writable: true, enumerable: false, configurable: true });
  }

  const methods = {
    constructor: VirtualDate,
    toString: formatter((d) => dateString(d) + " " + timeString(d)),
    toDateString: formatter(dateString),
    toTimeString: formatter(timeString),
    toLocaleString: formatter((d) => localeDate(d) + ", " + localeTime(d)),
    toLocaleDateString: formatter(localeDate),
    toLocaleTimeString: formatter(localeTime),
    getTimezoneOffset() {
      return valid(this) ? 0 : NaN;
    },
    getYear() {
      const y = utc(this, "getUTCFullYear");
      return y - 1900;
    },
    // setYear is Annex B's: a two-digit year means 19xx, and an invalid
    // time value starts from +0.
    setYear(y) {
      const t = time(this);
      let yy = +y;
      if (yy !== yy) return apply(native.setTime, this, [NaN]);
      yy = Math.trunc(yy);
      if (yy >= 0 && yy <= 99) yy += 1900;
      const d = construct(NativeDate, [t === t ? t : 0]);
      apply(native.setUTCFullYear, d, [yy]);
      return apply(native.setTime, this, [time(d)]);
    },
  };
  for (const name of ["FullYear", "Month", "Date", "Day", "Hours", "Minutes", "Seconds", "Milliseconds"]) {
    const getUTC = native["getUTC" + name];
    methods["get" + name] = { [`get${name}`]() { return apply(getUTC, this, []); } }[`get${name}`];
    const setUTC = native["setUTC" + name];
    if (setUTC !== undefined) {
      methods["set" + name] = { [`set${name}`](...args) { return apply(setUTC, this, args); } }[`set${name}`];
    }
  }
  for (const name of Object.keys(methods)) {
    define(proto, name, { value: methods[name], writable: true, enumerable: false, configurable: true });
  }
  define(globalThis, "Date", { value: VirtualDate, writable: true, enumerable: false, configurable: true });

  // sfc32, warmed up so nearby seeds diverge at once.
  let [a, b, c, d] = seed;
  const next = () => {
    const t = (((a + b) | 0) + d) | 0;
    d = (d + 1) | 0;
    a = b ^ (b >>> 9);
    b = (c + (c << 3)) | 0;
    c = (c << 21) | (c >>> 11);
    c = (c + t) | 0;
    return (t >>> 0) / 4294967296;
  };
  for (let i = 0; i < 15; i++) next();
  define(Math, "random", { value: function random() { return next(); }, writable: true, enumerable: false, configurable: true });

  delete globalThis.WeakRef;
  delete globalThis.FinalizationRegistry;
}
