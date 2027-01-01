const fs = require('node:fs');
const { parse } = require('internal/deps/acorn/acorn/dist/acorn');

const [file, pattern, ...selected] = JSON.parse(process.argv[1]);
const wanted = new Set(selected);
const matched = new Set();
const filter = new RegExp(pattern);
const registration = new Map();
const bindings = new Set();
const hooks = new Set(['before', 'after', 'beforeEach', 'afterEach']);

function refuse(reason) {
  throw new Error(`${file}: ${reason}`);
}

function bind(id, source, imported) {
  if (id.type !== 'Identifier' || bindings.has(id.name) || id.name === 'require') {
    refuse('unsupported test binding');
  }
  bindings.add(id.name);
  if (source === 'node:test') {
    if (!['test', 'it', 'describe', 'suite'].includes(imported) && !hooks.has(imported)) {
      refuse('unsupported node:test binding');
    }
    registration.set(id.name, imported);
  }
}

function checkCallback(node) {
  if (!node || typeof node !== 'object') return;
  if (node.type === 'Identifier' &&
      (registration.has(node.name) || ['require', 'eval', 'Function', 'module', 'process', 'global', 'globalThis', 'constructor'].includes(node.name))) {
    refuse('dynamic test registration cannot be scoped');
  }
  if (['ImportExpression', 'ThisExpression', 'MetaProperty'].includes(node.type)) {
    refuse('dynamic test registration cannot be scoped');
  }
  for (const child of Object.values(node)) {
    if (Array.isArray(child)) child.forEach(checkCallback);
    else if (child && typeof child === 'object') checkCallback(child);
  }
}

function declarations(statements, parents = [], parentMatches = false) {
  for (const stmt of statements) {
    if (stmt.type === 'ExpressionStatement' && stmt.directive) continue;
    if (parents.length === 0 && stmt.type === 'ImportDeclaration') {
      if (!stmt.specifiers.length && stmt.source.value === 'node:test') refuse('cannot scope a side-effect test import');
      for (const { local, imported, type } of stmt.specifiers) {
        bind(local, stmt.source.value, imported?.name ?? (type === 'ImportDefaultSpecifier' ? 'test' : 'namespace'));
      }
      continue;
    }
    if (parents.length === 0 && stmt.type === 'VariableDeclaration' && stmt.kind === 'const') {
      for (const { id, init } of stmt.declarations) {
        if (init?.type === 'CallExpression' && init.callee.name === 'require' &&
            init.arguments.length === 1 && typeof init.arguments[0].value === 'string') {
          const source = init.arguments[0].value;
          if (id.type === 'ObjectPattern') {
            for (const { key, value, computed } of id.properties) {
              if (computed || !key?.name || !value) refuse('unsupported require binding');
              bind(value, source, key.name);
            }
          } else {
            bind(id, source, 'test');
          }
          continue;
        }
        if (init?.type !== 'Literal') refuse('cannot scope a dynamic top-level declaration');
        bind(id, '', '');
      }
      continue;
    }
    const call = stmt.expression;
    const kind = call?.callee?.type === 'Identifier' && registration.get(call.callee.name);
    const [name, callback] = call?.arguments ?? [];
    if (hooks.has(kind) && call.type === 'CallExpression' && !call.optional && call.arguments.length === 1 &&
        ['ArrowFunctionExpression', 'FunctionExpression'].includes(name?.type) && !name.params.length) {
      checkCallback(name.body);
      continue;
    }
    if (!kind || call.type !== 'CallExpression' || call.optional || call.arguments.length !== 2 ||
        name?.type !== 'Literal' || typeof name.value !== 'string' || name.value.includes(' > ') ||
        !['ArrowFunctionExpression', 'FunctionExpression'].includes(callback?.type) || callback.params.length) {
      refuse('cannot scope a dynamic or unsupported test declaration');
    }
    const parts = [...parents, name.value];
    const nativeMatch = parentMatches || filter.test(name.value) || filter.test(parts.join(' ').trim());
    if (kind === 'describe' || kind === 'suite') {
      if (callback.async || callback.generator || callback.body.type !== 'BlockStatement') {
        refuse('cannot scope a dynamic suite');
      }
      declarations(callback.body.body, parts, nativeMatch);
    } else {
      const id = parts.join(' > ');
      if (nativeMatch && (!wanted.has(id) || matched.has(id))) {
        refuse(`ambiguous Node title ${JSON.stringify(id)}`);
      }
      if (nativeMatch) {
        checkCallback(callback.body);
        matched.add(id);
      }
    }
  }
}

const source = fs.readFileSync(file, 'utf8');
const syntax = parse(source, { ecmaVersion: 'latest', sourceType: 'module', allowHashBang: true });
declarations(syntax.body);
if (matched.size !== wanted.size) refuse('missing exact Node assertion case');
console.log('assertion scope verified');
