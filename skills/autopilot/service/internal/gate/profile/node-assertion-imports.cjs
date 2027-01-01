'use strict';

const { registerHooks, syncBuiltinESMExports } = require('node:module');
const hooks = require('node:test');
const { pathToFileURL } = require('node:url');

function hookContext(context) {
  return Object.freeze({
    __proto__: null,
    get signal() { return context.signal; },
    get name() { return context.name; },
    get fullName() { return context.fullName; },
    get filePath() { return context.filePath; },
    get passed() { return context.passed; },
    get attempt() { return context.attempt; },
    diagnostic(message) { context.diagnostic(message); },
    log(message, data) { context.log(message, data); },
  });
}

function scopedHook(register) {
  return (fn, options) => {
    if (typeof fn !== 'function') throw new TypeError('Expected a hook callback');
    // Node supplies the native context as both the argument and the receiver.
    const invoke = (context, done) => {
      const scope = hookContext(context);
      return done === undefined ? Reflect.apply(fn, scope, [scope]) : Reflect.apply(fn, scope, [scope, done]);
    };
    // Node uses function arity to supply its error-first completion callback.
    const callback = fn.length === 2 ? invoke : (context) => invoke(context);
    return register(callback, options);
  };
}

exports.before = scopedHook(hooks.before);
exports.after = scopedHook(hooks.after);
exports.beforeEach = scopedHook(hooks.beforeEach);
exports.afterEach = scopedHook(hooks.afterEach);
Object.freeze(module.exports);

const owner = pathToFileURL(process.env.AUTOPILOT_NODE_ASSERTION_FILE).href;
const hooksOnly = pathToFileURL(__filename).href;
const getBuiltinModule = process.getBuiltinModule;
process.getBuiltinModule = (id) => id === 'node:test' ? module.exports : getBuiltinModule(id);
syncBuiltinESMExports();

registerHooks({
  resolve(specifier, context, nextResolve) {
    const resolved = nextResolve(specifier, context);
    if (resolved.url === 'node:test' && context.parentURL !== owner) {
      return { ...resolved, url: hooksOnly, format: 'commonjs' };
    }
    return resolved;
  },
});
