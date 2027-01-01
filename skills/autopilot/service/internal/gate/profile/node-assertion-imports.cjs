const { registerHooks, syncBuiltinESMExports } = require('node:module');
const hooks = require('node:test');
const { pathToFileURL } = require('node:url');

exports.before = hooks.before;
exports.after = hooks.after;
exports.beforeEach = hooks.beforeEach;
exports.afterEach = hooks.afterEach;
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
