// Public provenance verifier for Capsulad releases and attested third-party
// native apps.
//
// The handler proves one narrow claim: a Sigstore/GitHub build attestation
// binds the submitted SHA-256 digest to an expected GitHub repository, an
// official workflow (for first-party kinds) and a GitHub Actions source
// identity. It never receives or fetches package or executable bytes, and it
// never trusts request or GitHub API metadata for the identity it reports.
//
// Verification uses @sigstore/verify with the Sigstore public-good trusted
// root for public repositories and with GitHub's private Sigstore trusted root
// for private-repository attestations. A public-instance bundle always
// requires a transparency-log entry; a private-instance bundle requires an
// RFC3161 timestamp. First-party kinds are additionally pinned to the official
// repository, workflow and immutable repository IDs.

import { X509Certificate } from '@sigstore/core';
import { bundleFromJSON } from '@sigstore/bundle';
import { getTrustedRoot } from '@sigstore/tuf';
import { Verifier, toTrustMaterial, toSignedEntity } from '@sigstore/verify';
import os from 'node:os';
import { NONCE_HEADER, isValidNonce, signJsonBody } from './signing.mjs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export const SERVICE = 'capsulad-provenance';
export const VERSION = '0.1.0';
export const VERIFY_PATH = '/api/v1/verify';

export const KIND_FIRST_PARTY_APP = 'first_party_app';
export const KIND_FIRST_PARTY_CORE = 'first_party_core';
export const KIND_GITHUB_ATTESTATION = 'github_attestation';

export const STATUS_VERIFIED = 'verified';
export const STATUS_NOT_FOUND = 'not_found';
export const STATUS_VERIFICATION_FAILED = 'verification_failed';
export const STATUS_UNAVAILABLE = 'unavailable';

const KINDS = new Set([
  KIND_FIRST_PARTY_APP,
  KIND_FIRST_PARTY_CORE,
  KIND_GITHUB_ATTESTATION,
]);

const OFFICIAL_OWNER = 'm4l3vich';
const OFFICIAL_REPOSITORY = 'm4l3vich/capsulad';
const OFFICIAL_REPOSITORY_ID = '1454367395';
const OFFICIAL_OWNER_ID = '23311163';

const OIDC_ISSUER = 'https://token.actions.githubusercontent.com';
const SLSA_STATEMENT_TYPE = 'https://in-toto.io/Statement/v1';
const SLSA_PROVENANCE_V1 = 'https://slsa.dev/provenance/v1';

// GitHub's private Sigstore instance uses this documented TUF mirror. The
// bootstrap root is pinned from github/cli (the same root embedded by
// `gh attestation trusted-root`); TUF updates it from the mirror. Keep it in
// sync with the maintained source when that source rotates its seed.
const GITHUB_TUF_MIRROR = 'https://tuf-repo.github.com';
const GITHUB_TUF_ROOT = fileURLToPath(new URL('./github-tuf-root.json', import.meta.url));
// GitHub used the slsa-framework build-type URI in earlier attestations and
// the actions.github.io URI now. Both are the GitHub Actions workflow build.
const GITHUB_ACTIONS_BUILD_TYPES = new Set([
  'https://actions.github.io/buildtypes/workflow/v1',
  'https://slsa-framework.github.io/github-actions-buildtypes/workflow/v1',
]);

const FIRST_PARTY_WORKFLOWS = {
  [KIND_FIRST_PARTY_APP]: {
    path: '.github/workflows/release-apps.yml',
    tag: /^apps-[0-9A-Za-z._-]+$/,
  },
  [KIND_FIRST_PARTY_CORE]: {
    path: '.github/workflows/release-core.yml',
    tag: /^v[0-9]+\.[0-9]+\.[0-9]+(?:[-.][0-9A-Za-z.-]+)?$/,
  },
};

// Published first-party subject names. An app digest is the canonical
// .tar.gz archive; the core digest is the running capsulad executable. The
// subject name is part of the kind, not caller-supplied metadata.
const APP_SUBJECT = /^(?:gnu|musl)__[A-Za-z0-9][A-Za-z0-9._-]*\.tar\.gz$/;
const CORE_SUBJECT = /^capsulad$/;

const SHA256_HEX = /^[0-9a-f]{64}$/;
const COMMIT_HEX = /^[0-9a-f]{40}(?:[0-9a-f]{24})?$/;
const REPOSITORY = /^([A-Za-z0-9][A-Za-z0-9-]{0,38})\/([A-Za-z0-9._-]{1,100})$/;
const WORKFLOW_PATH = /^\.github\/workflows\/[A-Za-z0-9][A-Za-z0-9._-]*\.ya?ml$/;
// Git refs that GitHub Actions can legally sign: branches and tags (including
// SemVer build metadata such as v1.2.3+build.4) plus pull-request merge/head
// refs. First-party release tags are still constrained separately below.
const WORKFLOW_REF_SOURCE =
  '(?:refs\\/(?:heads|tags)\\/[A-Za-z0-9._+@/-]+|refs\\/pull\\/[0-9]+\\/(?:merge|head))';
const WORKFLOW_DECLARATION = new RegExp(
  `^(\\.github\\/workflows\\/[A-Za-z0-9][A-Za-z0-9._-]*\\.ya?ml)(?:@(${WORKFLOW_REF_SOURCE}))?$`,
);
const WORKFLOW_REF = new RegExp(`^${WORKFLOW_REF_SOURCE}$`);
const SIGNER_SAN = new RegExp(
  `^https://github\\.com/[^/]+/[^/]+/\\.github/workflows/[^@]+@(?:${WORKFLOW_REF_SOURCE}|[0-9a-f]{40}|[0-9a-f]{64})$`,
);
const RUN_INVOCATION =
  /^https:\/\/github\.com\/[A-Za-z0-9][A-Za-z0-9-]{0,38}\/[A-Za-z0-9._-]{1,100}\/actions\/runs\/[0-9]+\/attempts\/[0-9]+$/;
const GITHUB_REPOSITORY_URI =
  /^https:\/\/github\.com\/([A-Za-z0-9][A-Za-z0-9-]{0,38}\/[A-Za-z0-9._-]{1,100})$/i;
const GIT_DEPENDENCY_URI = new RegExp(
  `^git\\+https://github\\.com/([A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100})(?:@(${WORKFLOW_REF_SOURCE}))?$`,
  'i',
);

// GitHub certificate extensions. The signed values are what identity checks
// compare against, not the GitHub API response and not the request body.
const OID = {
  eventName: '1.3.6.1.4.1.57264.1.2',
  workflowSha: '1.3.6.1.4.1.57264.1.3',
  workflowRepository: '1.3.6.1.4.1.57264.1.5',
  workflowRef: '1.3.6.1.4.1.57264.1.6',
  buildSignerDigest: '1.3.6.1.4.1.57264.1.10',
  runnerEnvironment: '1.3.6.1.4.1.57264.1.11',
  sourceRepositoryUri: '1.3.6.1.4.1.57264.1.12',
  sourceRepositoryDigest: '1.3.6.1.4.1.57264.1.13',
  sourceRepositoryRef: '1.3.6.1.4.1.57264.1.14',
  sourceRepositoryIdentifier: '1.3.6.1.4.1.57264.1.15',
  sourceRepositoryOwnerUri: '1.3.6.1.4.1.57264.1.16',
  sourceRepositoryOwnerIdentifier: '1.3.6.1.4.1.57264.1.17',
  buildConfigUri: '1.3.6.1.4.1.57264.1.18',
  buildConfigDigest: '1.3.6.1.4.1.57264.1.19',
  buildTrigger: '1.3.6.1.4.1.57264.1.20',
  runInvocationUri: '1.3.6.1.4.1.57264.1.21',
  sourceRepositoryVisibility: '1.3.6.1.4.1.57264.1.22',
};

const LIMITS = {
  maxBodyBytes: 1 << 20,
  maxUpstreamBytes: 4 << 20,
  maxAttestations: 8,
  maxBundles: 8,
  upstreamTimeoutMs: 8_000,
  trustTimeoutMs: 10_000,
  trustTtlMs: 6 * 60 * 60 * 1000,
};

class InvalidRequest extends Error {}
class EvidenceInvalid extends Error {}
class UpstreamUnavailable extends Error {}

function fail(message) {
  return { ok: false, reason: message };
}

function isObject(value) {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function lower(value) {
  return typeof value === 'string' ? value.toLowerCase() : '';
}

function sameRepository(left, right) {
  return lower(left) === lower(right) && typeof left === 'string' && left.length > 0;
}

function repositoryFromUri(value) {
  if (typeof value !== 'string') return undefined;
  const match = GITHUB_REPOSITORY_URI.exec(value);
  return match ? match[1] : undefined;
}

const GITHUB_WORKFLOW_URI =
  /^https:\/\/github\.com\/([A-Za-z0-9][A-Za-z0-9-]{0,38})\/([A-Za-z0-9._-]{1,100})\/(\.github\/workflows\/[A-Za-z0-9][A-Za-z0-9._-]*\.ya?ml)@(.+)$/;

// A GitHub workflow identity URI. The owner and repository are case
// insensitive; the workflow path and ref are not. Reusable-workflow signers
// record the signer commit as the ref, so a bare commit is accepted there.
export function parseWorkflowUri(value) {
  if (typeof value !== 'string' || value.length > 512) return undefined;
  if (/[\u0000-\u001f\u007f\s]/.test(value)) return undefined;
  const match = GITHUB_WORKFLOW_URI.exec(value);
  if (!match) return undefined;
  const [, owner, repo, workflowPath, ref] = match;
  if (workflowPath.includes('..') || ref.includes('..')) return undefined;
  if (!WORKFLOW_REF.test(ref) && !COMMIT_HEX.test(ref)) return undefined;
  return { owner, repo, path: workflowPath, ref };
}

export function sameWorkflowUri(left, right) {
  const a = parseWorkflowUri(left);
  const b = parseWorkflowUri(right);
  return (
    !!a &&
    !!b &&
    lower(a.owner) === lower(b.owner) &&
    lower(a.repo) === lower(b.repo) &&
    a.path === b.path &&
    a.ref === b.ref
  );
}

function sameGithubRepoUrl(left, right) {
  const pattern = /^https:\/\/github\.com\/([^/]+)\/([^/]+)(\/.*)$/;
  const a = typeof left === 'string' ? pattern.exec(left) : null;
  const b = typeof right === 'string' ? pattern.exec(right) : null;
  return (
    !!a &&
    !!b &&
    sameRepository(`${a[1]}/${a[2]}`, `${b[1]}/${b[2]}`) &&
    a[3] === b[3]
  );
}

function workflowUriFor(repository, workflow) {
  return `https://github.com/${repository}/${workflow.path}@${workflow.ref}`;
}

function isValidRepository(value) {
  if (typeof value !== 'string' || value.length > 140) return false;
  if (/[\u0000-\u001f\u007f\s]/.test(value)) return false;
  const match = REPOSITORY.exec(value);
  if (!match) return false;
  const repo = match[2];
  return repo !== '.' && repo !== '..' && !repo.includes('..');
}

function parseWorkflowDeclaration(value) {
  if (typeof value !== 'string' || value.length > 300) {
    throw new InvalidRequest('workflow must be a .github/workflows/*.yml declaration');
  }
  const match = WORKFLOW_DECLARATION.exec(value);
  if (!match) {
    throw new InvalidRequest('workflow must be a .github/workflows/*.yml declaration');
  }
  const workflowPath = match[1];
  const ref = match[2];
  if (workflowPath.includes('..') || (ref && ref.includes('..'))) {
    throw new InvalidRequest('workflow must not contain parent path components');
  }
  return { path: workflowPath, ref };
}

function parseRequest(payload, options) {
  if (!isObject(payload)) {
    throw new InvalidRequest('request body must be a JSON object');
  }
  const allowed = new Set(['kind', 'sha256', 'repository', 'workflow', 'bundle']);
  for (const key of Object.keys(payload)) {
    if (!allowed.has(key)) {
      throw new InvalidRequest('request body contains an unknown field');
    }
  }
  const { kind, sha256 } = payload;
  if (typeof kind !== 'string' || !KINDS.has(kind)) {
    throw new InvalidRequest('kind must be first_party_app, first_party_core or github_attestation');
  }
  if (typeof sha256 !== 'string' || !SHA256_HEX.test(sha256)) {
    throw new InvalidRequest('sha256 must be exactly 64 lowercase hexadecimal characters');
  }

  if (kind === KIND_GITHUB_ATTESTATION) {
    if (!isValidRepository(payload.repository)) {
      throw new InvalidRequest('repository must be owner/repo');
    }
    if (typeof payload.bundle !== 'string' || payload.bundle.length === 0) {
      throw new InvalidRequest('github_attestation requires an attached bundle');
    }
    if (Buffer.byteLength(payload.bundle, 'utf8') > options.maxBodyBytes) {
      throw new InvalidRequest('attestation bundle exceeds the size limit');
    }
    const workflow = payload.workflow === undefined
      ? undefined
      : parseWorkflowDeclaration(payload.workflow);
    return {
      kind,
      sha256,
      repository: payload.repository,
      workflow,
      bundle: payload.bundle,
    };
  }

  if ('repository' in payload || 'workflow' in payload || 'bundle' in payload) {
    throw new InvalidRequest('first-party verification accepts only kind and sha256');
  }
  return { kind, sha256, repository: OFFICIAL_REPOSITORY };
}

// Pre-verification selection only. The bundle is untrusted until
// Verifier.verify succeeds; the authenticated signer identity is used for
// every policy decision below.
function extText(certificate, oid) {
  const extension = certificate.extension(oid);
  if (!extension) return undefined;
  const value = extension.valueObj;
  if (value.subs && value.subs.length > 0) {
    const inner = value.subs[value.subs.length - 1];
    if (inner.tag && inner.tag.number === 12) return inner.value.toString('utf8');
  }
  return value.value.toString('utf8');
}

// @sigstore/verify exposes the certificate's extensions on the authenticated
// Signer as { oid: { id: number[] }, value: Buffer }. Values are either the
// raw UTF8String content (older Fulcio extensions) or the full DER UTF8String
// (newer ones), so accept both shapes without reaching into ASN.1 internals.
function derText(bytes) {
  if (bytes.length < 2) return bytes.toString('utf8');
  const tag = bytes[0];
  if (tag !== 0x0c && tag !== 0x13 && tag !== 0x16) return bytes.toString('utf8');
  let offset = 1;
  let length = bytes[offset++];
  if (length & 0x80) {
    const count = length & 0x7f;
    if (count === 0 || count > 4 || bytes.length < offset + count) {
      return bytes.toString('utf8');
    }
    length = 0;
    for (let index = 0; index < count; index += 1) {
      length = (length << 8) | bytes[offset++];
    }
  }
  if (offset + length > bytes.length) return bytes.toString('utf8');
  return bytes.subarray(offset, offset + length).toString('utf8');
}

function oidText(identity, oid) {
  if (!Array.isArray(identity?.oids)) return undefined;
  const entry = identity.oids.find(
    (candidate) => candidate?.oid?.id?.join('.') === oid,
  );
  if (!entry || !Buffer.isBuffer(entry.value)) return undefined;
  return derText(entry.value);
}

function leafCertificate(bundle) {
  const material = bundle.verificationMaterial;
  if (!material || !material.content) return undefined;
  const content = material.content;
  let raw;
  if (content.$case === 'certificate') {
    raw = content.certificate.rawBytes;
  } else if (content.$case === 'x509CertificateChain') {
    raw = content.x509CertificateChain.certificates?.[0]?.rawBytes;
  }
  if (!raw) return undefined;
  try {
    return X509Certificate.parse(Buffer.from(raw));
  } catch {
    return undefined;
  }
}

// GitHub signs private-repository attestations with its own Sigstore instance,
// which is trusted through the GitHub TUF root instead of the public-good root.
// The public instance always publishes a transparency-log entry; the private
// instance currently does not, and relies on an RFC 3161 timestamp. That
// distinction selects the verifier without ever lowering the public instance's
// transparency-log requirement.
export function isGithubPrivateIssuer(issuerText) {
  return typeof issuerText === 'string' && issuerText.toLowerCase().includes('githubapp.com');
}

function bundleHasTlog(bundle) {
  const entries = bundle?.verificationMaterial?.tlogEntries;
  return Array.isArray(entries) && entries.length > 0;
}

function instanceCandidates(bundle) {
  const certificate = leafCertificate(bundle);
  const visibility = certificate
    ? extText(certificate, OID.sourceRepositoryVisibility)
    : undefined;
  const issuer = certificate ? certificate.issuer.toString('latin1') : '';

  if (isGithubPrivateIssuer(issuer) || visibility === 'private') {
    return ['private'];
  }
  if (visibility === 'public') {
    return ['public'];
  }
  // A bundle with no tlog entry cannot satisfy the public-instance threshold,
  // so the private-instance verifier is the only one that can accept it.
  return bundleHasTlog(bundle) ? ['public'] : ['private'];
}

function parseBundles(text, maxBundles) {
  const trimmed = text.trim();
  if (trimmed.length === 0) {
    throw new EvidenceInvalid('attestation bundle is empty');
  }

  let documents;
  try {
    const parsed = JSON.parse(trimmed);
    if (Array.isArray(parsed)) {
      documents = parsed;
    } else if (isObject(parsed) && Array.isArray(parsed.attestations)) {
      documents = parsed.attestations.map((entry) => entry?.bundle ?? entry);
    } else {
      documents = [parsed];
    }
  } catch {
    const lines = trimmed.split(/\r?\n/).filter((line) => line.trim().length > 0);
    if (lines.length === 0) throw new EvidenceInvalid('attestation bundle is empty');
    documents = [];
    for (const line of lines) {
      try {
        documents.push(JSON.parse(line));
      } catch {
        throw new EvidenceInvalid('attestation bundle is not valid JSON or JSONL');
      }
    }
  }

  if (documents.length === 0) throw new EvidenceInvalid('attestation bundle is empty');
  if (documents.length > maxBundles) throw new EvidenceInvalid('attestation bundle contains too many entries');
  return documents;
}

function selectSubject(statement, request) {
  if (!Array.isArray(statement.subject)) {
    return fail('attestation statement has no subject list');
  }
  const matches = statement.subject.filter(
    (subject) =>
      isObject(subject) &&
      isObject(subject.digest) &&
      subject.digest.sha256 === request.sha256,
  );
  if (matches.length === 0) {
    return fail('attestation does not cover the submitted digest');
  }
  // A scripted first-party app is the same bytes in both the GNU and musl
  // channels, so one statement can list the same digest under two names. Any
  // matching subject with the kind's official name class is sufficient; every
  // match already covers the exact requested digest.
  if (request.kind === KIND_FIRST_PARTY_APP) {
    if (!matches.some((subject) => typeof subject.name === 'string' && APP_SUBJECT.test(subject.name))) {
      return fail('attestation subject is not an official app archive');
    }
  } else if (request.kind === KIND_FIRST_PARTY_CORE) {
    if (!matches.some((subject) => typeof subject.name === 'string' && CORE_SUBJECT.test(subject.name))) {
      return fail('attestation subject is not the capsulad core executable');
    }
  }
  // For a third-party attestation the signed file name is informational: the
  // requested digest is what the statement binds. It is never used as a path,
  // stored, or echoed, so no name whitelist is applied.
  return { ok: true };
}

function validatePredicate(statement, request, signerSan) {
  if (statement._type !== SLSA_STATEMENT_TYPE) {
    return fail('attestation statement type is not in-toto v1');
  }
  if (statement.predicateType !== SLSA_PROVENANCE_V1) {
    return fail('attestation predicate is not SLSA provenance v1');
  }

  const predicate = statement.predicate;
  if (!isObject(predicate)) return fail('attestation has no SLSA predicate');
  const buildDefinition = predicate.buildDefinition;
  const runDetails = predicate.runDetails;
  if (!isObject(buildDefinition)) return fail('attestation has no build definition');
  if (!isObject(runDetails)) return fail('attestation has no run details');
  if (!GITHUB_ACTIONS_BUILD_TYPES.has(buildDefinition.buildType)) {
    return fail('attestation was not produced by the GitHub Actions build type');
  }

  const external = buildDefinition.externalParameters;
  const internal = buildDefinition.internalParameters;
  if (!isObject(external) || !isObject(external.workflow)) {
    return fail('attestation has no workflow parameters');
  }
  if (!isObject(internal) || !isObject(internal.github)) {
    return fail('attestation has no GitHub parameters');
  }

  const workflow = external.workflow;
  const github = internal.github;

  if (!sameRepository(repositoryFromUri(workflow.repository), request.repository)) {
    return fail('attestation repository does not match the requested repository');
  }
  if (typeof workflow.path !== 'string' || !WORKFLOW_PATH.test(workflow.path)) {
    return fail('attestation workflow path is invalid');
  }
  if (request.kind !== KIND_GITHUB_ATTESTATION) {
    if (workflow.path !== FIRST_PARTY_WORKFLOWS[request.kind].path) {
      return fail('attestation workflow is not the official workflow for this kind');
    }
  } else if (request.workflow?.path && workflow.path !== request.workflow.path) {
    return fail('attestation workflow does not match the declared workflow');
  }
  if (typeof workflow.ref !== 'string' || !WORKFLOW_REF.test(workflow.ref)) {
    return fail('attestation workflow ref is invalid');
  }
  if (request.workflow?.ref && workflow.ref !== request.workflow.ref) {
    return fail('attestation workflow ref does not match the declared ref');
  }
  if (request.kind !== KIND_GITHUB_ATTESTATION) {
    const tag = workflow.ref.startsWith('refs/tags/') ? workflow.ref.slice('refs/tags/'.length) : '';
    if (!FIRST_PARTY_WORKFLOWS[request.kind].tag.test(tag)) {
      return fail('attestation workflow ref is not an official release tag');
    }
  }

  if (typeof github.repository_id !== 'string' || !/^[0-9]{1,32}$/.test(github.repository_id)) {
    return fail('attestation repository id is invalid');
  }
  if (typeof github.repository_owner_id !== 'string' || !/^[0-9]{1,32}$/.test(github.repository_owner_id)) {
    return fail('attestation repository owner id is invalid');
  }
  if (request.kind !== KIND_GITHUB_ATTESTATION) {
    if (github.repository_id !== OFFICIAL_REPOSITORY_ID) {
      return fail('attestation repository id is not the official repository');
    }
    if (github.repository_owner_id !== OFFICIAL_OWNER_ID) {
      return fail('attestation repository owner id is not the official owner');
    }
    if (github.event_name !== 'push') {
      return fail('attestation build trigger is not a release tag push');
    }
    if (github.runner_environment !== 'github-hosted') {
      return fail('attestation was not built on a GitHub-hosted runner');
    }
  } else {
    if (typeof github.event_name !== 'string' || github.event_name.length === 0 || github.event_name.length > 64) {
      return fail('attestation build trigger is invalid');
    }
    if (
      github.runner_environment !== undefined &&
      (typeof github.runner_environment !== 'string' || github.runner_environment.length > 64)
    ) {
      return fail('attestation runner environment is invalid');
    }
  }

  const dependencies = buildDefinition.resolvedDependencies;
  if (!Array.isArray(dependencies) || dependencies.length === 0) {
    return fail('attestation has no resolved source dependency');
  }
  let dependency;
  for (const candidate of dependencies) {
    if (!isObject(candidate) || typeof candidate.uri !== 'string') continue;
    const match = GIT_DEPENDENCY_URI.exec(candidate.uri);
    if (!match) continue;
    if (!sameRepository(match[1], request.repository)) continue;
    if (request.kind !== KIND_GITHUB_ATTESTATION && match[2] !== workflow.ref) continue;
    if (
      !isObject(candidate.digest) ||
      typeof candidate.digest.gitCommit !== 'string' ||
      !COMMIT_HEX.test(candidate.digest.gitCommit)
    ) {
      continue;
    }
    dependency = candidate;
    break;
  }
  if (!dependency) {
    return fail('attestation has no resolved source commit for the requested repository');
  }
  const commitSha = dependency.digest.gitCommit;

  if (typeof runDetails.builder?.id !== 'string') {
    return fail('attestation has no builder identity');
  }
  // GitHub has published two official builder identities: a workflow identity
  // and the shared GitHub-hosted runner identity. The former may name the
  // caller workflow or a reusable signer workflow in another repository.
  const sourceWorkflowUri = workflowUriFor(request.repository, workflow);
  const builderId = runDetails.builder.id;
  if (request.kind !== KIND_GITHUB_ATTESTATION) {
    if (!sameWorkflowUri(builderId, sourceWorkflowUri)) {
      return fail('attestation builder identity does not match the official workflow');
    }
  } else {
    const recognized =
      builderId === 'https://github.com/actions/runner/github-hosted' ||
      sameWorkflowUri(builderId, sourceWorkflowUri) ||
      (typeof signerSan === 'string' && sameWorkflowUri(builderId, signerSan));
    if (!recognized) {
      return fail('attestation builder identity is not a recognized GitHub Actions builder');
    }
  }

  if (typeof runDetails.metadata?.invocationId !== 'string') {
    return fail('attestation has no workflow invocation identity');
  }
  if (!RUN_INVOCATION.test(runDetails.metadata.invocationId)) {
    return fail('attestation workflow invocation identity is invalid');
  }
  const invocation = /^https:\/\/github\.com\/([^/]+)\/([^/]+)\/actions\/runs\/[0-9]+\/attempts\/[0-9]+$/.exec(
    runDetails.metadata.invocationId,
  );
  if (!invocation || !sameRepository(`${invocation[1]}/${invocation[2]}`, request.repository)) {
    return fail('attestation workflow invocation is not in the requested repository');
  }

  return {
    ok: true,
    workflow: {
      path: workflow.path,
      ref: workflow.ref,
      repository: repositoryFromUri(workflow.repository),
    },
    github: {
      repositoryId: github.repository_id,
      repositoryOwnerId: github.repository_owner_id,
      eventName: github.event_name,
      invocationId: runDetails.metadata.invocationId,
    },
    commitSha,
  };
}

export function verifyCertificateIdentity(identity, request, predicate, instance) {
  if (!identity) {
    return fail('attestation has no verified signing identity');
  }
  const san = identity.subjectAlternativeName;
  if (!parseWorkflowUri(san)) {
    return fail('certificate signing identity is not a GitHub Actions workflow');
  }
  const sourceWorkflowUri = workflowUriFor(request.repository, predicate.workflow);
  if (request.kind !== KIND_GITHUB_ATTESTATION) {
    // First-party evidence must be signed by the official workflow itself,
    // not by a reusable workflow in another repository.
    if (!sameWorkflowUri(san, sourceWorkflowUri)) {
      return fail('certificate signing identity does not match the official workflow');
    }
  }

  const issuer = identity.extensions?.issuer;
  if (issuer !== OIDC_ISSUER) {
    return fail('certificate issuer is not the GitHub Actions OIDC issuer');
  }

  // First-party releases must be built on GitHub-hosted runners. The SLSA
  // predicate repeats this, but only the certificate extension is signed by
  // the Fulcio-issued identity and cannot be shaped by the workflow payload.
  const runnerEnvironment = oidText(identity, OID.runnerEnvironment);
  if (request.kind !== KIND_GITHUB_ATTESTATION && runnerEnvironment !== 'github-hosted') {
    return fail('certificate runner environment is not GitHub-hosted');
  }

  const eventName = oidText(identity, OID.eventName);
  if (eventName !== predicate.github.eventName) {
    return fail('certificate build trigger does not match the predicate');
  }
  const workflowSha = oidText(identity, OID.workflowSha);
  if (workflowSha !== predicate.commitSha) {
    return fail('certificate workflow commit does not match the predicate');
  }
  const workflowRepository = oidText(identity, OID.workflowRepository);
  if (!sameRepository(workflowRepository, request.repository)) {
    return fail('certificate repository does not match the requested repository');
  }
  const workflowRef = oidText(identity, OID.workflowRef);
  if (workflowRef !== predicate.workflow.ref) {
    return fail('certificate workflow ref does not match the predicate');
  }
  const sourceRepositoryUri = oidText(identity, OID.sourceRepositoryUri);
  if (sourceRepositoryUri !== undefined) {
    if (!sameRepository(repositoryFromUri(sourceRepositoryUri), request.repository)) {
      return fail('certificate source repository does not match the requested repository');
    }
  } else if (request.kind !== KIND_GITHUB_ATTESTATION) {
    return fail('certificate is missing the signed source repository');
  }
  const sourceRepositoryDigest = oidText(identity, OID.sourceRepositoryDigest);
  if (sourceRepositoryDigest !== undefined && sourceRepositoryDigest !== predicate.commitSha) {
    return fail('certificate source commit does not match the predicate');
  }
  const sourceRepositoryRef = oidText(identity, OID.sourceRepositoryRef);
  if (sourceRepositoryRef !== undefined && sourceRepositoryRef !== predicate.workflow.ref) {
    return fail('certificate source ref does not match the predicate');
  }
  if (request.kind !== KIND_GITHUB_ATTESTATION) {
    if (sourceRepositoryDigest === undefined || sourceRepositoryRef === undefined) {
      return fail('certificate is missing the signed source identity');
    }
  }
  const sourceRepositoryIdentifier = oidText(identity, OID.sourceRepositoryIdentifier);
  if (sourceRepositoryIdentifier !== undefined) {
    if (sourceRepositoryIdentifier !== predicate.github.repositoryId) {
      return fail('certificate repository id does not match the predicate');
    }
  } else if (request.kind !== KIND_GITHUB_ATTESTATION) {
    return fail('certificate is missing the signed repository id');
  }
  const sourceOwnerUri = oidText(identity, OID.sourceRepositoryOwnerUri);
  if (sourceOwnerUri !== undefined) {
    const expectedOwnerUri = `https://github.com/${request.repository.split('/')[0]}`;
    if (lower(sourceOwnerUri) !== lower(expectedOwnerUri)) {
      return fail('certificate repository owner does not match the requested repository');
    }
  }
  const sourceOwnerIdentifier = oidText(identity, OID.sourceRepositoryOwnerIdentifier);
  if (sourceOwnerIdentifier !== undefined) {
    if (sourceOwnerIdentifier !== predicate.github.repositoryOwnerId) {
      return fail('certificate repository owner id does not match the predicate');
    }
  } else if (request.kind !== KIND_GITHUB_ATTESTATION) {
    return fail('certificate is missing the signed repository owner id');
  }

  // .1.10 is the signer workflow commit. For a reusable workflow it differs
  // from the source commit, so it is compared with the signer identity, not
  // with the caller's commit.
  const signerDigest = oidText(identity, OID.buildSignerDigest);
  if (signerDigest !== undefined) {
    if (!COMMIT_HEX.test(signerDigest)) {
      return fail('certificate signing workflow commit is invalid');
    }
    const signer = parseWorkflowUri(san);
    if (signer && COMMIT_HEX.test(signer.ref) && signerDigest !== signer.ref) {
      return fail('certificate signing workflow commit does not match its identity');
    }
  } else if (request.kind !== KIND_GITHUB_ATTESTATION) {
    return fail('certificate is missing the signing workflow commit');
  }

  // .1.18 is the caller/source workflow URI; .1.19 is its commit. These bind
  // the attested build definition even when the signer is a reusable workflow
  // in another repository.
  const buildConfigUri = oidText(identity, OID.buildConfigUri);
  if (buildConfigUri !== undefined) {
    if (!sameWorkflowUri(buildConfigUri, sourceWorkflowUri)) {
      return fail('certificate build configuration does not match the source workflow');
    }
  } else if (request.kind !== KIND_GITHUB_ATTESTATION) {
    return fail('certificate is missing the signed build configuration');
  }
  const buildConfigDigest = oidText(identity, OID.buildConfigDigest);
  if (buildConfigDigest !== undefined && buildConfigDigest !== predicate.commitSha) {
    return fail('certificate build configuration commit does not match the predicate');
  }
  if (buildConfigDigest === undefined && request.kind !== KIND_GITHUB_ATTESTATION) {
    return fail('certificate is missing the signed build configuration commit');
  }

  const buildTrigger = oidText(identity, OID.buildTrigger);
  if (buildTrigger !== undefined && buildTrigger !== predicate.github.eventName) {
    return fail('certificate build trigger does not match the predicate');
  }
  const runInvocation = oidText(identity, OID.runInvocationUri);
  if (
    runInvocation !== undefined &&
    !sameGithubRepoUrl(runInvocation, predicate.github.invocationId)
  ) {
    return fail('certificate invocation does not match the predicate');
  }
  const visibility = oidText(identity, OID.sourceRepositoryVisibility);
  if (instance === 'private') {
    if (visibility !== undefined && visibility !== 'private') {
      return fail('certificate visibility does not match the private trust instance');
    }
  } else {
    if (visibility !== undefined && visibility !== 'public') {
      return fail('certificate visibility does not match the public trust instance');
    }
    if (request.kind !== KIND_GITHUB_ATTESTATION && visibility === undefined) {
      return fail('certificate is missing the signed repository visibility');
    }
  }
  if (request.kind !== KIND_GITHUB_ATTESTATION) {
    if (
      buildTrigger === undefined ||
      runInvocation === undefined ||
      sourceOwnerIdentifier === undefined
    ) {
      return fail('certificate is missing the signed GitHub build identity');
    }
  }
  return { ok: true, san };
}

function verifyBundle(bundle, request, verifier, instance, now, trustedRootCurrent) {
  if (!instanceCandidates(bundle).includes(instance)) {
    return fail('attestation trust instance does not match its certificate');
  }
  if (instance === 'private' && bundleHasTlog(bundle)) {
    return fail('private-instance attestation contains a transparency log entry');
  }
  if (bundle.content?.$case !== 'dsseEnvelope') {
    return fail('attestation is not a DSSE statement');
  }

  let signer;
  try {
    signer = verifier.verify(toSignedEntity(bundle), {
      subjectAlternativeName: SIGNER_SAN,
      extensions: { issuer: OIDC_ISSUER },
    });
  } catch (error) {
    const code = typeof error?.code === 'string' && /^[A-Z_]{1,40}$/.test(error.code)
      ? ` (${error.code})`
      : '';
    return fail(`Sigstore verification failed${code}`);
  }

  const envelope = bundle.content.dsseEnvelope;
  if (envelope.payloadType !== 'application/vnd.in-toto+json') {
    return fail('attestation payload is not an in-toto statement');
  }
  let statement;
  try {
    statement = JSON.parse(envelope.payload.toString('utf8'));
  } catch {
    return fail('attestation payload is not valid JSON');
  }

  const identity = signer.identity;
  if (!identity || typeof identity.subjectAlternativeName !== 'string') {
    return fail('verified signer identity is unavailable');
  }
  const subject = selectSubject(statement, request);
  if (!subject.ok) return subject;
  const predicate = validatePredicate(statement, request, identity.subjectAlternativeName);
  if (!predicate.ok) return predicate;
  const certificate = verifyCertificateIdentity(identity, request, predicate, instance);
  if (!certificate.ok) return certificate;

  return {
    ok: true,
    evidence: {
      repository: predicate.workflow.repository,
      repositoryId: predicate.github.repositoryId,
      workflow: predicate.workflow.path,
      workflowRef: predicate.workflow.ref,
      commitSha: predicate.commitSha,
      verifiedAt: now(),
      trustedRootCurrent,
    },
  };
}

function safeDetail(message) {
  return typeof message === 'string' && message.length > 0 && message.length <= 300
    ? message
    : 'attestation did not validate';
}

function result(status, sha256, detail, evidence) {
  const body = { status, sha256, detail: safeDetail(detail) };
  if (status === STATUS_VERIFIED && evidence) {
    body.repository = evidence.repository;
    body.repository_id = evidence.repositoryId;
    body.workflow = evidence.workflow;
    body.workflow_ref = evidence.workflowRef;
    body.commit_sha = evidence.commitSha;
    body.verified_at_unix_ms = evidence.verifiedAt;
    body.trusted_root_current = evidence.trustedRootCurrent;
  }
  return body;
}

async function readResponseBytes(response, maxBytes) {
  if (!response.body || typeof response.body.getReader !== 'function') {
    const text = await response.text();
    if (Buffer.byteLength(text, 'utf8') > maxBytes) {
      throw new UpstreamUnavailable('GitHub API response exceeded the size limit');
    }
    return text;
  }
  const reader = response.body.getReader();
  const chunks = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    total += value.byteLength;
    if (total > maxBytes) {
      await reader.cancel();
      throw new UpstreamUnavailable('GitHub API response exceeded the size limit');
    }
    chunks.push(Buffer.from(value));
  }
  return Buffer.concat(chunks).toString('utf8');
}

async function lookupFirstParty(request, options) {
  const owner = OFFICIAL_OWNER;
  const repo = OFFICIAL_REPOSITORY.split('/')[1];
  const url = new URL(
    `https://api.github.com/repos/${owner}/${repo}/attestations/sha256:${request.sha256}`,
  );
  url.searchParams.set('per_page', String(options.maxAttestations));

  const headers = {
    accept: 'application/vnd.github+json',
    'x-github-api-version': '2022-11-28',
    'user-agent': `${SERVICE}/${VERSION}`,
  };
  if (options.githubToken) {
    headers.authorization = `Bearer ${options.githubToken}`;
  }

  const controller = new AbortController();
  let timedOut = false;
  const timer = setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, options.upstreamTimeoutMs);
  const onAbort = () => controller.abort();
  request.signal?.addEventListener('abort', onAbort, { once: true });

  try {
    let response;
    try {
      response = await options.fetchImpl(url.toString(), {
        method: 'GET',
        headers,
        redirect: 'error',
        signal: controller.signal,
      });
    } catch {
      if (timedOut) {
        throw new UpstreamUnavailable('GitHub API request timed out');
      }
      if (request.signal?.aborted) {
        throw new UpstreamUnavailable('verification cancelled');
      }
      throw new UpstreamUnavailable('GitHub API request failed');
    }

    if (response.redirected) {
      throw new UpstreamUnavailable('GitHub API redirected unexpectedly');
    }
    if (response.status === 404) {
      return { status: STATUS_NOT_FOUND, detail: 'no published attestation for this digest' };
    }
    if (response.status === 401 || response.status === 403 || response.status === 429) {
      const remaining = response.headers?.get?.('x-ratelimit-remaining');
      const detail = remaining === '0'
        ? 'GitHub API rate limit exhausted'
        : 'GitHub API access denied';
      throw new UpstreamUnavailable(detail);
    }
    if (!response.ok) {
      throw new UpstreamUnavailable(`GitHub API returned HTTP ${response.status}`);
    }

    const text = await readResponseBytes(response, options.maxUpstreamBytes);
    let payload;
    try {
      payload = JSON.parse(text);
    } catch {
      throw new UpstreamUnavailable('GitHub API returned invalid JSON');
    }
    if (!isObject(payload) || !Array.isArray(payload.attestations)) {
      throw new UpstreamUnavailable('GitHub API response has no attestations list');
    }

    const bundles = payload.attestations
      .slice(0, options.maxAttestations)
      .map((entry) => entry?.bundle)
      .filter((bundle) => isObject(bundle));
    if (bundles.length === 0) {
      return { status: STATUS_NOT_FOUND, detail: 'no published attestation for this digest' };
    }
    return { status: STATUS_VERIFIED, bundles };
  } finally {
    clearTimeout(timer);
    request.signal?.removeEventListener?.('abort', onAbort);
  }
}

function makeTrustProvider(options, settings) {
  let cached;
  let inflight;
  const clock = typeof options.now === 'function' ? options.now : Date.now;

  return async function getTrustMaterial() {
    const now = clock();
    if (cached && now - cached.at < options.trustTtlMs) {
      return { material: cached.material, at: cached.at, current: true };
    }
    if (!inflight) {
      const tufOptions = {
        cachePath: settings.cacheDir,
        timeout: options.trustTimeoutMs,
      };
      if (settings.mirrorURL) tufOptions.mirrorURL = settings.mirrorURL;
      if (settings.rootPath) tufOptions.rootPath = settings.rootPath;
      inflight = getTrustedRoot(tufOptions)
        .then((root) => {
          const at = clock();
          const material = toTrustMaterial(root);
          cached = { at, material };
          return { material, at, current: true };
        })
        .finally(() => {
          inflight = undefined;
        });
    }
    return inflight;
  };
}

function defaultPublicTrustMaterialProvider(options) {
  return makeTrustProvider(options, {
    cacheDir: path.join(os.tmpdir(), 'capsulad-provenance-tuf-public'),
  });
}

function defaultPrivateTrustMaterialProvider(options) {
  return makeTrustProvider(options, {
    cacheDir: path.join(os.tmpdir(), 'capsulad-provenance-tuf-github'),
    mirrorURL: GITHUB_TUF_MIRROR,
    rootPath: GITHUB_TUF_ROOT,
  });
}

function readRequestBody(req, maxBytes) {
  if (req.body !== undefined && req.body !== null) {
    let bytes;
    if (Buffer.isBuffer(req.body)) bytes = req.body;
    else if (req.body instanceof Uint8Array) bytes = Buffer.from(req.body);
    else if (typeof req.body === 'string') bytes = Buffer.from(req.body, 'utf8');
    else if (typeof req.body === 'object') {
      bytes = Buffer.from(JSON.stringify(req.body), 'utf8');
    } else {
      throw new InvalidRequest('request body must be JSON');
    }
    if (bytes.length > maxBytes) {
      throw new InvalidRequest('request body exceeds the size limit');
    }
    return Promise.resolve(bytes);
  }

  return new Promise((resolve, reject) => {
    const chunks = [];
    let total = 0;
    let settled = false;
    const failWith = (error) => {
      if (settled) return;
      settled = true;
      reject(error);
    };
    req.on('data', (chunk) => {
      if (settled) return;
      const bytes = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
      total += bytes.length;
      if (total > maxBytes) {
        failWith(new InvalidRequest('request body exceeds the size limit'));
        req.destroy?.();
        return;
      }
      chunks.push(bytes);
    });
    req.on('error', () => failWith(new InvalidRequest('request body could not be read')));
    req.on('end', () => {
      if (settled) return;
      settled = true;
      resolve(Buffer.concat(chunks));
    });
    req.on('aborted', () => failWith(new InvalidRequest('request was cancelled')));
  });
}

function send(res, statusCode, body, nonce = null, signer = null) {
  if (res.writableEnded || res.destroyed) return;
  const { payload, signature } = signJsonBody(signer, nonce ? { ...body, nonce } : body);
  res.statusCode = statusCode;
  res.setHeader?.('content-type', 'application/json; charset=utf-8');
  res.setHeader?.('content-length', String(payload.length));
  res.setHeader?.('cache-control', 'no-store');
  res.setHeader?.('x-content-type-options', 'nosniff');
  res.setHeader?.('referrer-policy', 'no-referrer');
  if (signature) res.setHeader?.('x-capsulad-provenance-signature', signature);
  res.end(payload);
}

export function createHandler(overrides = {}) {
  const responseSigner = overrides.signer ?? null;
  const options = {
    ...LIMITS,
    fetchImpl: globalThis.fetch,
    githubToken: process.env.PROVENANCE_GITHUB_TOKEN || '',
    now: () => Date.now(),
    ...overrides,
  };
  if (typeof options.fetchImpl !== 'function') {
    throw new TypeError('fetch is unavailable');
  }
  const publicTrustProvider = overrides.getTrustMaterial
    ?? defaultPublicTrustMaterialProvider(options);
  const privateTrustProvider = overrides.getPrivateTrustMaterial
    ?? defaultPrivateTrustMaterialProvider(options);
  const verifierOptions = {
    public: { tlogThreshold: 1, ctlogThreshold: 1, timestampThreshold: 1 },
    // GitHub's private instance currently has no transparency log; an RFC 3161
    // timestamp is mandatory. This configuration is never used for the public
    // instance, which always requires a verified transparency-log entry.
    private: { tlogThreshold: 0, ctlogThreshold: 0, timestampThreshold: 1 },
  };
  const trustCache = new Map();
  const trustInflight = new Map();
  const verifierCache = new WeakMap();

  function trustIsCurrent(entry) {
    return !!entry && options.now() - entry.at < options.trustTtlMs;
  }

  function trustEntry(resolved) {
    if (isObject(resolved) && 'material' in resolved) {
      return {
        material: resolved.material,
        at: typeof resolved.at === 'number' ? resolved.at : options.now(),
        current: resolved.current !== false,
      };
    }
    return { material: resolved, at: options.now(), current: true };
  }

  async function resolveTrustMaterial(instance, provider) {
    const cached = trustCache.get(instance);
    if (trustIsCurrent(cached)) return cached;
    let pending = trustInflight.get(instance);
    if (!pending) {
      pending = Promise.resolve()
        .then(() => provider())
        .then((resolved) => {
          const entry = trustEntry(resolved);
          trustCache.set(instance, entry);
          return entry;
        })
        .finally(() => trustInflight.delete(instance));
      trustInflight.set(instance, pending);
    }
    return pending;
  }

  function verifierFor(instance, material) {
    if ((typeof material === 'object' && material !== null) || typeof material === 'function') {
      let byInstance = verifierCache.get(material);
      if (!byInstance) {
        byInstance = new Map();
        verifierCache.set(material, byInstance);
      }
      let verifier = byInstance.get(instance);
      if (!verifier) {
        verifier = new Verifier(material, verifierOptions[instance]);
        byInstance.set(instance, verifier);
      }
      return verifier;
    }
    return new Verifier(material, verifierOptions[instance]);
  }

  return async function provenanceHandler(req, res) {
    let sha256 = '';
    let nonce = null;
    const respond = (statusCode, body) => send(res, statusCode, body, nonce, responseSigner);
    const clientAbort = new AbortController();
    const onAborted = () => clientAbort.abort();
    req.once?.('aborted', onAborted);
    try {
      const parsedUrl = new URL(req.url || '/', 'http://localhost');
      if (parsedUrl.pathname !== VERIFY_PATH) {
        respond(404, {
          status: STATUS_NOT_FOUND,
          sha256,
          detail: 'unknown endpoint',
        });
        return;
      }
      if ((req.method || 'GET').toUpperCase() !== 'POST') {
        res.setHeader?.('allow', 'POST');
        respond(405, {
          status: 'invalid_request',
          sha256,
          detail: 'method not allowed',
        });
        return;
      }

      const nonceHeader = req.headers?.[NONCE_HEADER];
      if (nonceHeader !== undefined) {
        if (!isValidNonce(nonceHeader)) {
          respond(400, {
            status: 'invalid_request',
            sha256,
            detail: 'invalid nonce',
          });
          return;
        }
        nonce = nonceHeader;
      }

      const raw = await readRequestBody(req, options.maxBodyBytes);
      if (raw.length === 0) {
        throw new InvalidRequest('request body is empty');
      }
      let payload;
      try {
        payload = JSON.parse(raw.toString('utf8'));
      } catch {
        throw new InvalidRequest('request body is not valid JSON');
      }

      const request = parseRequest(payload, options);
      sha256 = request.sha256;
      request.signal = clientAbort.signal;

      let candidates;
      if (request.kind === KIND_GITHUB_ATTESTATION) {
        candidates = parseBundles(request.bundle, options.maxBundles);
      } else {
        const lookup = await lookupFirstParty(request, options);
        if (lookup.status === STATUS_NOT_FOUND) {
          respond(200, result(STATUS_NOT_FOUND, sha256, lookup.detail));
          return;
        }
        candidates = lookup.bundles;
      }

      let lastReason = 'no attestation matched the submitted digest and expected identity';
      let unavailableTrust = false;
      const trustByInstance = new Map();
      const trustFor = (instance) => {
        if (!trustByInstance.has(instance)) {
          const provider = instance === 'private' ? privateTrustProvider : publicTrustProvider;
          trustByInstance.set(instance, resolveTrustMaterial(instance, provider));
        }
        return trustByInstance.get(instance);
      };
      for (const candidate of candidates) {
        let bundle;
        try {
          bundle = bundleFromJSON(candidate);
        } catch {
          lastReason = 'attestation is not a valid Sigstore bundle';
          continue;
        }
        for (const instance of instanceCandidates(bundle)) {
          let trust;
          try {
            trust = await trustFor(instance);
          } catch {
            unavailableTrust = true;
            continue;
          }
          let verifier;
          try {
            verifier = verifierFor(instance, trust.material);
          } catch {
            unavailableTrust = true;
            continue;
          }
          const verified = verifyBundle(
            bundle,
            request,
            verifier,
            instance,
            options.now,
            trust.current,
          );
          if (verified.ok) {
            respond(200, result(STATUS_VERIFIED, sha256, 'attestation verified', verified.evidence));
            return;
          }
          if (verified.reason) lastReason = verified.reason;
        }
      }

      if (unavailableTrust) {
        throw new UpstreamUnavailable('Sigstore trusted root is unavailable for this attestation');
      }
      respond(200, result(STATUS_VERIFICATION_FAILED, sha256, lastReason));
    } catch (error) {
      if (error instanceof InvalidRequest) {
        respond(400, {
          status: 'invalid_request',
          sha256,
          detail: safeDetail(error.message),
        });
        return;
      }
      if (error instanceof EvidenceInvalid) {
        respond(200, result(STATUS_VERIFICATION_FAILED, sha256, error.message));
        return;
      }
      if (error instanceof UpstreamUnavailable) {
        respond(503, result(STATUS_UNAVAILABLE, sha256, error.message));
        return;
      }
      respond(503, result(STATUS_UNAVAILABLE, sha256, 'internal verification error'));
    } finally {
      req.removeListener?.('aborted', onAborted);
    }
  };
}

const provenanceHandler = createHandler();

export default provenanceHandler;
