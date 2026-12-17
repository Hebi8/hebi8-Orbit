// Release verification retries a failed test once. Annotate every test that
// passed only on a retry so it stays visible and gets fixed instead of hidden.
import { appendFileSync } from 'node:fs';

export default class FlakyReporter {
  flaky = [];

  onTestCaseResult(testCase) {
    const { flaky, retryCount } = testCase.diagnostic();
    if (flaky) this.flaky.push({ file: testCase.module.moduleId, name: testCase.fullName, retryCount });
  }

  onTestRunEnd() {
    if (this.flaky.length === 0) return;
    const root = `${process.cwd()}/`;
    const lines = this.flaky.map((t) => `${t.file.replace(root, 'web/')} > ${t.name} (passed after ${t.retryCount} retry)`);
    for (const line of lines) console.log(`::warning title=Flaky frontend test::${line}`);
    if (process.env.GITHUB_STEP_SUMMARY) {
      appendFileSync(process.env.GITHUB_STEP_SUMMARY, `### Flaky frontend tests\n\n${lines.map((l) => `- ${l}`).join('\n')}\n\n`);
    }
  }
}
