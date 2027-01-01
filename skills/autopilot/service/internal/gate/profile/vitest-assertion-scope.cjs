const { createRequire } = require('node:module');
const { resolve } = require('node:path');

module.exports = class AssertionScope {
  constructor() {
    const fromRepo = createRequire(resolve('package.json'));
    const { version } = fromRepo('vitest/package.json');
    if (!/^5\.1\.\d+$/.test(version)) {
      throw new Error(`Cannot verify assertion discovery for Vitest ${version}`);
    }
    this.file = process.env.AUTOPILOT_VITEST_ASSERTION_FILE;
    if (!this.file) throw new Error('Missing Vitest assertion file');
  }

  onTestRunStart(specifications) {
    const files = specifications.map((spec) => spec.moduleId);
    if (files.length !== 1 || resolve(files[0]) !== this.file) {
      throw new Error(`Cannot scope Vitest assertions to ${this.file}: discovered ${JSON.stringify(files)}`);
    }
  }
};
