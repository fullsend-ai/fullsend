// workflow_test.go supplies both github-script bodies and the composite
// action's shell step. Replace curl itself so no credentials leave this test.
const assert = require('node:assert/strict');
const {execFileSync} = require('node:child_process');
const {createHash} = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const [snapshot, prepare, mint] = JSON.parse(fs.readFileSync(0, 'utf8'));
const AsyncFunction = (async () => {}).constructor;
const run = script => new AsyncFunction('github', 'context', 'core', 'require', script);
const load = name => {
  assert.equal(name, './fullsend/hack/check-repos-apply/push.cjs');
  return require('./push.cjs');
};

const tmp = process.argv[2];
const before = '1'.repeat(40), after = '2'.repeat(40), later = '3'.repeat(40), pin = 'a'.repeat(40);
const ref = 'refs/heads/release/Main';
const repo = {owner: 'acme', repo: 'api'};
const repository = {id: 5, full_name: 'acme/api', fork: false, default_branch: 'release/Main'};
const noAuth = 'version: 1\ngithub:\n  fullsend_ref: ' + pin + '\n  repos:\n    - name: acme/api\n';
const manifest = Buffer.from(noAuth + '  inference:\n    auth: vertex-wif\n');
const blobId = bytes => createHash('sha1').update('blob ' + bytes.length + '\0').update(bytes).digest('hex');
const sha = blobId(manifest);
const file = {path: 'repos.yaml', mode: '100644', type: 'blob', sha, size: manifest.length};
const base = {
  context: {eventName: 'push', ref, sha: after, repo, payload: {before, after, ref, created: false, deleted: false, repository}},
  env: {GITHUB_REPOSITORY: 'acme/api', CALLER_REF: 'Acme/API/.github/workflows/fullsend-repos.yml@' + ref,
        CALLER_SHA: after, GITHUB_SERVER_URL: 'https://github.com', WORKFLOW_SHA: pin},
  trees: {[before]: [{...file, sha: 'b'.repeat(40)}], [after]: [file], [later]: [{...file}]},
  head: after, current: {...repository}, content: manifest.toString('base64')
};

function mockGitHub(f) {
  const response = data => ({data});
  return {rest: {
    git: {
      getCommit: ({commit_sha}) => {
        f.reads.push(commit_sha);
        return response({sha: commit_sha, tree: {sha: commit_sha}});
      },
      getTree: ({tree_sha}) => {
        if (!f.trees[tree_sha]) throw new Error('Unavailable commit');
        return response({sha: tree_sha, truncated: !!f.truncated, tree: f.trees[tree_sha]});
      },
      getBlob: ({file_sha}) => {
        assert.equal(file_sha, f.trees[after][0].sha);
        return response({sha: file_sha, encoding: 'base64', content: f.content});
      }
    },
    repos: {
      get: () => response(f.current),
      getBranch: ({branch}) => response({name: branch, commit: {sha: f.head}})
    }
  }};
}

function mockMint(request, deny) {
  const curl = `
    curl() {
      if [[ "\${!#}" == 'https://oidc.invalid/?test&audience=fullsend-mint' ]]; then
        echo '{"value":"test-oidc"}'
        return
      fi
      [[ "\${!#}" == 'https://mint.invalid/v1/token' ]] || return 1
      local out body auth
      while (( $# )); do
        case "$1" in
          -o) out=$2 ;;
          -d) body=$2 ;;
          -H) if [[ "$2" == 'Authorization: Bearer test-oidc' ]]; then auth=ok; fi ;;
        esac
        shift
      done
      [[ "$auth" == ok ]] || return 1
      echo "$body" >> requests
      if [[ "$DENY" == yes ]]; then echo 403; return 22; fi
      echo '{"token":"test-installer"}' > "$out"
      echo 200
    }
  `;
  execFileSync('bash', ['-c', curl + mint], {stdio: 'pipe', env: {
    PATH: process.env.PATH, ACTIONS_ID_TOKEN_REQUEST_URL: 'https://oidc.invalid/?test',
    ACTIONS_ID_TOKEN_REQUEST_TOKEN: 'test', MINT_URL: 'https://mint.invalid', GITHUB_OUTPUT: 'output',
    ROLE: request.role, LEVEL: request.level, REPOS: request.repos, DENY: deny ? 'yes' : 'no'
  }});
}

async function exercise(f) {
  const github = mockGitHub(f);
  Object.assign(process.env, f.env, {GITHUB_WORKSPACE: process.cwd()});
  const core = {warning: () => {}};
  const blob = await run(snapshot)(github, f.context, core, load);
  if (blob === '') return;
  assert.deepEqual(fs.readFileSync('repos.yaml'), Buffer.from(f.content, 'base64'));
  execFileSync(path.join(tmp, 'check'), {stdio: 'pipe'});
  process.env.MANIFEST_BLOB = blob;
  const request = await run(prepare)(github, f.context, core, load);
  mockMint(request, f.deny);
}

async function check(name, change, expected) {
  const f = structuredClone(base);
  f.reads = [];
  change(f);
  process.chdir(fs.mkdtempSync(path.join(tmp, 'run-')));
  if (expected === 'invalid manifest') {
    await assert.rejects(exercise(f), err => err.stderr?.toString().includes('expected a valid GitHub repos.yaml'), name);
    assert.deepEqual(f.reads, [before, after], name);
  } else if (expected === 'reject' || expected === 'denied') await assert.rejects(exercise(f), undefined, name);
  else await exercise(f);
  if (expected === 'skip creation') {
    assert.deepEqual(f.reads, [], name);
    assert.equal(fs.existsSync('repos.yaml'), false, name);
  }
  const requested = expected === 'allow' || expected === 'denied';
  assert.equal(fs.existsSync('requests'), requested, name);
  if (requested) {
    // Parsing the whole file also catches duplicate requests.
    assert.deepEqual(JSON.parse(fs.readFileSync('requests', 'utf8')),
      {role: 'installer', level: 'write', repos: ['api']}, name);
  }
  assert.equal(fs.existsSync('output'), expected === 'allow', name);
  if (expected === 'allow') assert.equal(fs.readFileSync('output', 'utf8'), 'token=test-installer\n');
  console.log('ok', name);
}

function setManifest(f, yaml) {
  const bytes = Buffer.from(yaml);
  Object.assign(f.trees[after][0], {size: bytes.length, sha: blobId(bytes)});
  f.content = bytes.toString('base64');
}

async function main() {
  await check('reviewed change', () => {}, 'allow');
  await check('first manifest', f => { f.trees[before] = []; }, 'allow');
  await check('replace a directory with a manifest', f => {
    f.trees[before] = [{path: 'repos.yaml', type: 'tree', mode: '040000', sha: before}];
  }, 'allow');
  await check('replace a symlink with a regular file using the same blob', f => {
    f.trees[before] = [{...file, mode: '120000'}];
  }, 'allow');
  await check('new default branch has no base to compare', f => {
    f.context.payload.created = true;
    f.context.payload.before = '0'.repeat(40);
  }, 'skip creation');
  await check('invalid inference auth stops before request preparation', f => {
    setManifest(f, noAuth + '  inference:\n    auth: invalid\n');
  }, 'invalid manifest');
  await check('missing inference auth stops before request preparation', f => {
    setManifest(f, noAuth);
  }, 'invalid manifest');
  await check('gateway only', f => {
    setManifest(f, noAuth + '      config:\n        inference:\n          gateway:\n            url: https://gateway.example.org\n            audience: fullsend-gateway\n');
  }, 'allow');
  await check('rerun after unrelated push', f => { f.head = later; f.env.GITHUB_RUN_ATTEMPT = '2'; }, 'allow');
  await check('mint denial', f => { f.deny = true; }, 'denied');
  await check('unchanged root', f => { f.trees[before] = [file]; }, 'skip');
  await check('renamed away', f => { f.trees[after][0].path = 'sub/repos.yaml'; }, 'skip');
  for (const [name, change] of Object.entries({
    schedule: f => { f.context.eventName = 'schedule'; },
    pull_request: f => { f.context.eventName = 'pull_request'; },
    dispatch: f => { f.context.eventName = 'workflow_dispatch'; },
    fork: f => { f.context.payload.repository.fork = true; },
    deleted: f => { f.context.payload.deleted = true; },
    'wrong repository': f => { f.context.payload.repository.full_name = 'someone/api'; },
    'wrong branch': f => { f.context.payload.repository.default_branch = 'main'; },
    'other caller': f => { f.env.CALLER_REF = 'acme/api/other/fullsend-repos.yml@' + ref; },
    'path case': f => { f.env.CALLER_REF = f.env.CALLER_REF.replace('fullsend-', 'Fullsend-'); },
    'ref case': f => { f.env.CALLER_REF = f.env.CALLER_REF.toLowerCase(); },
    'missing caller SHA': f => { f.env.CALLER_SHA = ''; },
    'other caller commit': f => { f.env.CALLER_SHA = before; },
    'wrong after': f => { f.context.payload.after = later; },
    'zero before': f => { f.context.payload.before = '0'.repeat(40); },
    'zero before without creation flag': f => {
      delete f.context.payload.created;
      f.context.payload.before = '0'.repeat(40);
    },
    'creation with zero after': f => {
      f.context.payload.created = true;
      f.context.payload.before = f.context.payload.after = f.env.CALLER_SHA = f.context.sha = '0'.repeat(40);
    },
    'creation with a nonzero before': f => { f.context.payload.created = true; },
    'creation with malformed before': f => { f.context.payload.created = true; f.context.payload.before = '0'; },
    'creation with a different caller': f => {
      f.context.payload.created = true;
      f.context.payload.before = '0'.repeat(40);
      f.env.CALLER_SHA = before;
    },
    'unavailable before': f => { delete f.trees[before]; },
    'invalid previous object ID': f => { f.trees[before][0].sha = 'invalid'; },
    'truncated tree': f => { f.truncated = true; },
    symlink: f => { f.trees[after][0].mode = '120000'; },
    'pushed directory': f => { Object.assign(f.trees[after][0], {type: 'tree', mode: '040000'}); },
    'current symlink': f => { f.head = later; f.trees[later][0].mode = '120000'; },
    'current directory': f => { f.head = later; Object.assign(f.trees[later][0], {type: 'tree', mode: '040000'}); },
    oversized: f => { f.trees[after][0].size = 1024 * 1024 + 1; },
    'wrong bytes': f => { f.content = Buffer.alloc(manifest.length).toString('base64'); },
    'wrong CLI pin': f => { f.env.WORKFLOW_SHA = before; },
    'changed default branch': f => { f.current.default_branch = 'other'; },
    'superseded rerun': f => { f.head = later; f.trees[later][0].sha = before; },
    'removed manifest': f => { f.head = later; f.trees[later] = []; }
  })) await check(name, change, 'reject');
}

main().catch(err => { console.error(err); process.exitCode = 1; });
