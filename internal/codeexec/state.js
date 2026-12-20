// The state prelude. It evaluates to a function of the transport factory,
// the value limits and the enabled stores that installs store and load when
// kv is enabled and blob when blobs are. The host functions and the __blob
// binding namespace it captures leave the global object, so only these
// wrappers reach the state: store only with encodings the transport codec
// produced, blob only with the argument shapes the host expects.
((factory, limits, enabled) => {
  "use strict";
  const define = Object.defineProperty;
  const freeze = Object.freeze;
  const parse = JSON.parse;
  const ErrorType = Error;
  const TypeErrorType = TypeError;
  const PromiseType = Promise;
  const codec = factory(limits);
  const kvStore = globalThis.__kvStore;
  const kvLoad = globalThis.__kvLoad;
  const blobHost = globalThis.__blob;
  delete globalThis.__kvStore;
  delete globalThis.__kvLoad;
  delete globalThis.__blob;
  const refused = (code, message) => {
    const err = new ErrorType(message);
    err.code = code;
    return err;
  };
  const checkKey = (key) => {
    if (typeof key !== "string") throw refused("INVALID_KEY", "key must be a string");
  };
  const constant = (value) => ({ value, enumerable: false, writable: false, configurable: false });
  if (enabled.kv) {
    define(globalThis, "store", constant((key, value) => {
      checkKey(key);
      let encoded = "";
      const remove = value === undefined;
      if (!remove) {
        try {
          encoded = codec.encode(value);
        } catch (err) {
          if (codec.isByteLimitError(err)) throw refused("KV_LIMIT_EXCEEDED", "value encodes to more than " + limits.Bytes + " bytes");
          throw err;
        }
      }
      const reply = kvStore(key, encoded, remove);
      if (reply !== "") {
        const r = parse(reply);
        throw refused(r.code, r.message);
      }
    }));
    define(globalThis, "load", constant((key) => {
      checkKey(key);
      const text = kvLoad(key);
      return text === "" ? undefined : parse(text);
    }));
  }
  if (enabled.blob) {
    // Blob data goes through the generic binding path (JSON.stringify,
    // canonicalized by the host), not the transport codec, which is far
    // slower on megabytes of text.
    const hostWrite = blobHost.write;
    const hostRead = blobHost.read;
    define(globalThis, "blob", constant(freeze({
      write: (data) => {
        if (data === undefined) return PromiseType.reject(new TypeErrorType("blob data must not be undefined"));
        return hostWrite(typeof data === "string" ? { text: data } : { json: data });
      },
      read: (id, opts) => {
        if (opts !== null && typeof opts === "object" && (opts.offset !== undefined || opts.length !== undefined)) {
          return hostRead({ id, offset: opts.offset, length: opts.length });
        }
        const as = opts !== null && typeof opts === "object" && opts.as !== undefined ? opts.as : "text";
        return hostRead({ id, as });
      },
    })));
  }
})
