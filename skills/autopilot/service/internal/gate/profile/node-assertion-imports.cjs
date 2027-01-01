const { registerHooks } = require('node:module');
const { pathToFileURL } = require('node:url');

const owner = pathToFileURL(process.env.AUTOPILOT_NODE_ASSERTION_FILE).href;
registerHooks({
  resolve(specifier, context, nextResolve) {
    const resolved = nextResolve(specifier, context);
    if (resolved.url === 'node:test' && context.parentURL !== owner) {
      throw new Error('Cannot scope a node:test registration from an imported module');
    }
    return resolved;
  },
});
