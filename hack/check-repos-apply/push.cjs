// Run only from the verified upstream checkout. Never load adopter code.
const {createHash} = require('node:crypto');
const fs = require('node:fs');

const zeroSHA = '0'.repeat(40);

function isSHA(value) {
  return typeof value === 'string' && /^[a-f0-9]{40}$/.test(value) && value !== zeroSHA;
}

// Read the root tree, since a push payload or a paginated file comparison
// can omit a changed manifest. A missing entry is valid before bootstrap.
async function manifestEntryAt(github, repo, sha) {
  if (!isSHA(sha)) throw new Error('Expected a commit SHA.');
  const {data: commit} = await github.rest.git.getCommit({...repo, commit_sha: sha});
  if (commit.sha !== sha || !isSHA(commit.tree.sha)) throw new Error('Unexpected push commit.');
  const {data: tree} = await github.rest.git.getTree({...repo, tree_sha: commit.tree.sha});
  if (tree.sha !== commit.tree.sha || tree.truncated !== false) throw new Error('Incomplete root tree.');
  const entry = tree.tree.find(entry => entry.path === 'repos.yaml');
  if (entry && !isSHA(entry.sha)) throw new Error('Invalid repos.yaml object ID.');
  return entry;
}

function isRegularFile(entry) {
  return entry?.type === 'blob' && ['100644', '100755'].includes(entry.mode);
}

async function manifestAt(github, repo, sha) {
  const file = await manifestEntryAt(github, repo, sha);
  if (file && !isRegularFile(file)) throw new Error('Expected a regular repos.yaml.');
  return file;
}

async function snapshot(github, context, env) {
  const {before, after, repository, ref, created, deleted} = context.payload;
  const branch = repository?.default_branch;
  const repo = env.GITHUB_REPOSITORY;
  const caller = env.CALLER_REF || '';
  const slug = caller.split('/.github/workflows/')[0];
  if (context.eventName !== 'push' || deleted !== false || repository?.fork !== false ||
      !branch || ref !== 'refs/heads/' + branch || context.ref !== ref ||
      !repo || !Number.isSafeInteger(repository.id) || repository.id <= 0 ||
      repository.full_name?.toLowerCase() !== repo.toLowerCase() ||
      (context.repo.owner + '/' + context.repo.repo).toLowerCase() !== repo.toLowerCase() ||
      slug.toLowerCase() !== repo.toLowerCase() ||
      caller !== slug + '/.github/workflows/fullsend-repos.yml@' + ref ||
      !isSHA(after) || after !== context.sha || env.CALLER_SHA !== after) {
    throw new Error('Expected the managed caller at the default-branch push commit.');
  }

  // ADR 0184 requires two commits. Branch creation has no previous tree.
  // A bootstrap PR on an existing branch can still add the first manifest.
  if (created === true && before === zeroSHA) {
    console.log('Skipping apply on branch creation. No base commit to compare.');
    return '';
  }
  if (created === true || !isSHA(before)) throw new Error('Expected a valid push base commit.');

  // A push can replace a directory or symlink with the first real manifest.
  // Only the pushed and current versions must be regular files.
  const previous = await manifestEntryAt(github, context.repo, before);
  const file = await manifestAt(github, context.repo, after);
  if (!file || (isRegularFile(previous) && file.sha === previous.sha)) return '';
  if (!Number.isSafeInteger(file.size) || file.size < 1 || file.size > 1024 * 1024) {
    throw new Error('Expected a nonempty repos.yaml of at most 1 MiB.');
  }
  const {data: blob} = await github.rest.git.getBlob({...context.repo, file_sha: file.sha});
  if (blob.sha !== file.sha || blob.encoding !== 'base64' || typeof blob.content !== 'string') {
    throw new Error('Could not read the pushed repos.yaml.');
  }
  const bytes = Buffer.from(blob.content, 'base64');
  // A Git blob ID covers the header and bytes, including any trailing newline.
  const id = createHash('sha1').update('blob ' + bytes.length + '\0').update(bytes).digest('hex');
  if (bytes.length !== file.size || id !== file.sha) throw new Error('Incomplete repos.yaml.');
  fs.writeFileSync('repos.yaml', bytes, {flag: 'wx'});
  return file.sha;
}

async function prepareRequest(github, context, reviewedBlob) {
  const repo = context.repo;
  const {data: current} = await github.rest.repos.get(repo);
  if (current.id !== context.payload.repository.id || current.fork !== false ||
      current.default_branch !== context.payload.repository.default_branch) {
    throw new Error('The target repository or default branch changed.');
  }
  const {data: head} = await github.rest.repos.getBranch({...repo, branch: current.default_branch});
  const file = await manifestAt(github, repo, head.commit.sha);
  if (head.name !== current.default_branch || !isSHA(reviewedBlob) || file?.sha !== reviewedBlob) {
    throw new Error('A newer push superseded this repos.yaml.');
  }
  return {role: 'installer', level: 'write', repos: repo.repo};
}

module.exports = {snapshot, prepareRequest};
