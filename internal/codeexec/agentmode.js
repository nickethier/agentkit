// The AgentMode prelude. It evaluates to a function of the transport factory
// and the script's value limits that installs the agent.* intrinsics and
// returns nothing. The host hooks it captures leave the global object, so
// only these wrappers can record a completion or a return value, and only
// as encodings the transport codec produced.
((factory, limits) => {
  "use strict";
  const codec = factory(limits);
  const completed = __completed;
  const complete = __complete;
  const recordReturn = __return;
  const validate = __validate;
  const schemaText = __outputSchema();
  delete globalThis.__completed;
  delete globalThis.__complete;
  delete globalThis.__return;
  delete globalThis.__validate;
  delete globalThis.__outputSchema;
  const parse = JSON.parse;
  const freeze = Object.freeze;
  const define = Object.defineProperty;
  const alreadyRequested = () => {
    const err = new Error("agent.complete was already called");
    err.code = "COMPLETION_ALREADY_REQUESTED";
    return err;
  };
  const schema = schemaText === "" ? undefined : codec.parseFrozen(schemaText);
  const output = freeze({
    schema,
    validate: (value) => {
      // A value the codec refuses is passed as an invalid encoding, so the
      // host reports the same transport issue OutputSchema.Validate does.
      let encoded;
      try { encoded = codec.encode(value); } catch { encoded = ""; }
      return parse(validate(encoded));
    },
  });
  define(globalThis, "agent", { value: freeze({
    // An omitted output completes with null.
    complete: (value = null) => {
      if (completed()) throw alreadyRequested();
      const encoded = codec.encode(value);
      // Encoding can run user code (proxy traps) that completes first.
      if (!complete(encoded)) throw alreadyRequested();
      return codec.parseFrozen(encoded);
    },
    output,
  }), enumerable: false, writable: false, configurable: false });
  // The script wrapper's return handler: records the encoded return value
  // and settles the script. Calling it early just ends the script with that
  // value, as a return would.
  define(globalThis, "__agentReturn", { value: (value) => {
    checkChildren();
    recordReturn(value === undefined ? "" : codec.encode(value), value !== undefined);
  }, enumerable: false, writable: false, configurable: false });

  // agents.*, when the host installed the agent bindings. Children are
  // scoped to the script: a handle is open from its spawn until its
  // result() or cancel() settles with the child's outcome, and a script
  // that ends with an open handle fails with CHILDREN_PENDING.
  let checkChildren = () => {};
  const host = globalThis.__agents;
  if (host === undefined) return;
  delete globalThis.__agents;
  const spawnChild = host.spawn;
  const childResult = host.result;
  const cancelChild = host.cancel;
  const open = Object.create(null);
  let openCount = 0;
  const observe = (id) => {
    if (open[id] === true) {
      delete open[id];
      openCount--;
    }
  };
  checkChildren = () => {
    if (openCount === 0) return;
    const err = new Error("CHILDREN_PENDING: children not awaited or cancelled: " + Object.keys(open).join(", "));
    err.code = "CHILDREN_PENDING";
    throw err;
  };
  const childError = (e) => {
    const err = new Error(e.message);
    err.code = e.code;
    err.childId = e.childId;
    err.childCode = e.childCode;
    return err;
  };
  const handle = (id) => freeze({
    id,
    // A rejection is the host failing to tell the outcome, so the handle
    // stays open; a delivered value, success or failure, observes it.
    result: () => childResult({ id }).then((r) => {
      observe(id);
      if (r.error != null) throw childError(r.error);
      return r.result;
    }),
    cancel: (reason) => cancelChild(reason === undefined ? { id } : { id, reason: String(reason) }).then(() => {
      observe(id);
    }),
  });
  const spawn = (request) => spawnChild(request).then((r) => {
    if (open[r.id] !== true) {
      open[r.id] = true;
      openCount++;
    }
    return handle(r.id);
  });
  define(globalThis, "agents", { value: freeze({
    spawn,
    dispatch: (request) => spawn(request).then((h) => h.result()),
  }), enumerable: false, writable: false, configurable: false });
  const exitScript = globalThis.exit;
  globalThis.exit = () => {
    checkChildren();
    exitScript();
  };
})
