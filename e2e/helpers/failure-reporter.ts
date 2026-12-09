import type {
  Reporter,
  FullResult,
  TestCase,
  TestResult,
} from "@playwright/test/reporter";
import * as fs from "fs";
import * as path from "path";

// Prints each failure as it happens (title, error, location, artifacts) and
// repeats the failing and flaky tests at the end, so a long run's output
// ends with what to look at instead of a bare count.

const ANSI = /\x1b\[[0-9;]*m/g;
const MAX_LINES = 12;

// Cause tags tell an environment problem from a product bug at a glance. The
// order matters: the first matching rule wins.
//   infrastructure: the admin CLI, the API or the socket failed, not the page
//   timeout:        the test or a wait ran out of time
//   strict-mode:    a locator matched more than one element (a test bug)
//   assertion:      the page or API did not match the expectation (the default)
const CAUSES: [string, RegExp][] = [
  ["infrastructure", /admin CLI failed|ETIMEDOUT|ECONNREFUSED|ECONNRESET|socket hang up|getaddrinfo|EAI_AGAIN/],
  ["timeout", /Test timeout of \d+ms exceeded|Timeout \d+ms exceeded|exceeded while waiting/],
  ["strict-mode", /strict mode violation/],
];

function classify(status: string, message: string): string {
  if (status === "timedOut") return "timeout";
  for (const [tag, re] of CAUSES) if (re.test(message)) return tag;
  return "assertion";
}

// The first API error_id in a message, if the failure quoted one.
function errorId(message: string): string | undefined {
  return message.match(/error_id["':\s=]+([A-Za-z0-9_-]{6,})/)?.[1];
}

interface Failure {
  title: string;
  project: string;
  retry: number;
  cause: string;
  error_id?: string;
  message: string;
  location: string;
  artifacts: string[];
}

function describe(test: TestCase, result: TestResult): Failure {
  const error = result.errors[0];
  const lines = (error?.message ?? "no error message").replace(ANSI, "").split("\n");
  const message =
    lines.length > MAX_LINES
      ? [...lines.slice(0, MAX_LINES), `... (${lines.length - MAX_LINES} more lines)`].join("\n")
      : lines.join("\n");
  const loc = error?.location ?? test.location;
  const raw = error?.message ?? "";
  return {
    title: test.titlePath().filter(Boolean).join(" › "),
    project: test.parent.project()?.name ?? "?",
    retry: result.retry,
    cause: classify(result.status, raw),
    error_id: errorId(raw),
    message,
    location: `${loc.file}:${loc.line}`,
    artifacts: result.attachments
      .filter((a) => a.path && (a.name === "trace" || a.name === "screenshot" || a.name === "video"))
      .map((a) => `${a.name}: ${a.path}`),
  };
}

function print(label: string, f: Failure): void {
  const lines = [
    `✘ ${label} [${f.project}] (retry ${f.retry}) ${f.title}`,
    `  cause: ${f.cause}${f.error_id ? ` (API error_id ${f.error_id})` : ""}`,
    `  at ${f.location}`,
    ...f.message.split("\n").map((l) => `  ${l}`),
    ...f.artifacts.map((a) => `  ${a}`),
  ];
  console.log(lines.join("\n"));
}

// The sidecar the runner reads: $E2E_FAILURES_FILE when set (the runner uses
// e2e/runs/<stamp>.failures.jsonl, outside test-results/, which Playwright
// empties at the start of every `playwright test` call), else
// test-results/failures.jsonl.
function sidecarPath(): string {
  return process.env.E2E_FAILURES_FILE || path.resolve(__dirname, "..", "test-results", "failures.jsonl");
}

export default class FailureReporter implements Reporter {
  // The first failed attempt of every test that failed at least once. Whether
  // it is a failure or a flake is only known after its last attempt, so the
  // classification happens in onEnd from test.outcome().
  private firstFailure = new Map<TestCase, Failure>();
  private failed: Failure[] = [];
  private flaky: Failure[] = [];

  onTestEnd(test: TestCase, result: TestResult) {
    if (result.status === "passed" || result.status === "skipped") return;
    const f = describe(test, result);
    if (!this.firstFailure.has(test)) this.firstFailure.set(test, f);
    // Printed as it happens; a retry may still pass, which the summary shows.
    const retrying = result.retry < test.retries;
    const label = retrying ? "failed attempt (retrying)" : result.status === "timedOut" ? "TIMEOUT" : "FAILED";
    print(label, f);
  }

  onEnd(result: FullResult) {
    for (const [test, f] of this.firstFailure) {
      const outcome = test.outcome();
      if (outcome === "flaky") this.flaky.push(f);
      else if (outcome === "unexpected") this.failed.push(f);
    }
    const bar = "─".repeat(72);
    console.log(`\n${bar}\nFAILURE SUMMARY (${result.status})`);
    if (this.failed.length === 0) console.log("no failed tests");
    for (const f of this.failed) {
      console.log(`✘ [${f.cause}] [${f.project}] ${f.title}\n  ${f.message.split("\n")[0]}\n  at ${f.location}`);
    }
    if (this.flaky.length > 0) {
      console.log(`\nflaky (failed, then passed on retry): ${this.flaky.length}`);
      for (const f of this.flaky) {
        console.log(`~ [${f.cause}] [${f.project}] ${f.title}\n  ${f.message.split("\n")[0]}`);
      }
    }
    console.log(bar);
    this.writeSidecar();
  }

  // Appends one line per failed or flaky test. The runner calls Playwright
  // once per spec file, so each call appends; the runner starts each run
  // with a new file. Key order matters: the runner greps for
  // "outcome":"failed","cause":"infrastructure".
  private writeSidecar() {
    const rows = [
      ...this.failed.map((f) => ["failed", f] as const),
      ...this.flaky.map((f) => ["flaky", f] as const),
    ];
    if (rows.length === 0) return;
    const file = sidecarPath();
    fs.mkdirSync(path.dirname(file), { recursive: true });
    const lines = rows.map(([outcome, f]) =>
      JSON.stringify({
        title: f.title,
        project: f.project,
        outcome,
        cause: f.cause,
        error_id: f.error_id ?? null,
        error: f.message.split("\n")[0],
        location: f.location,
      }),
    );
    fs.appendFileSync(file, lines.join("\n") + "\n");
  }
}
