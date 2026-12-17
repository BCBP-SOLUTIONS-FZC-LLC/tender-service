// Posts or updates one sticky pull request comment that summarises this CI run's job results.
// ci.yml's pr-summary job requires this file and awaits the exported async function, passing
// github and context through. JOB_RESULTS (toJSON(needs)), COVERAGE_PCT and COVERAGE_MIN are read
// from the environment the calling step sets.

const MARKER = "<!-- ci-pr-summary -->";

// Job ids of ci.yml and their labels, in pipeline order.
const JOB_LABELS = [
  ["validate-test", "Tests, race detector on unit packages, per-package coverage"],
  ["validate-quality", "Quality gate (lint, guards, sqlc, alerts, Helm, design sync)"],
  ["build-image", "Dockerfile lint and image build (cache)"],
  ["trivy", "Trivy CVE scan"],
  ["validate-dependencies", "OWASP Dependency-Check"],
  ["push", "Push, sign and attest (main only)"],
];

function icon(result) {
  if (result === "success") return "✅";
  if (result === "skipped") return "⏭️";
  if (result === "cancelled") return "🚫";
  return "❌";
}

function render(jobResults, coveragePct, coverageMin, repoUrl) {
  const present = JOB_LABELS.filter(([id]) => jobResults[id]);
  const rows = present
    .map(([id, label]) => `| ${icon(jobResults[id].result)} | ${label} | \`${jobResults[id].result}\` |`)
    .join("\n");
  const coverageOk = parseFloat(coveragePct) >= parseFloat(coverageMin);
  const coverageRow =
    coveragePct === "n/a"
      ? `| ❔ | Total coverage ≥ ${coverageMin}% | \`n/a\` |`
      : `| ${coverageOk ? "✅" : "❌"} | Total coverage ≥ ${coverageMin}% | \`${coveragePct}%\` |`;

  // push runs on main only, so on a pull request it reports skipped; that is not a failure.
  const results = present.map(([id]) => jobResults[id].result);
  const nothingFailed = results.every((r) => r === "success" || r === "skipped");
  const headline = nothingFailed ? "✅ All checks passed" : "❌ Some checks failed";

  return [
    MARKER,
    `## ${headline}`,
    "",
    "| | Check | Result |",
    "|---|---|---|",
    rows,
    coverageRow,
    "",
    "📦 Image built for `linux/amd64`; merges to `main` are signed with Cosign and carry an SBOM and provenance.",
    `🔍 [Security tab](${repoUrl}/security)`,
  ].join("\n");
}

module.exports = async function prSummary({ github, context }) {
  const jobResults = JSON.parse(process.env.JOB_RESULTS || "{}");
  const coveragePct = process.env.COVERAGE_PCT || "n/a";
  const coverageMin = process.env.COVERAGE_MIN || "95";
  const { owner, repo } = context.repo;
  const body = render(jobResults, coveragePct, coverageMin, `https://github.com/${owner}/${repo}`);

  const comments = await github.paginate(github.rest.issues.listComments, {
    owner,
    repo,
    issue_number: context.issue.number,
  });
  const existing = comments.find((c) => c.body && c.body.includes(MARKER));

  if (existing) {
    await github.rest.issues.updateComment({ owner, repo, comment_id: existing.id, body });
  } else {
    await github.rest.issues.createComment({ owner, repo, issue_number: context.issue.number, body });
  }
};

module.exports.render = render;
