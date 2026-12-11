// Checks the hand-written TypeScript models against the Go wire types.
//
// wire-manifest.json is generated from the Go sources by
// `go test ./internal/wiremanifest -update` (and that Go test fails when the file
// is stale). Every interface or object type in a *.models.ts file whose name
// matches a Go JSON struct (or is mapped to one in GO_NAME below) must declare
// every Go field (UNREAD lists the ones a model leaves out on purpose) and no
// other, each optional exactly when Go tags it omitempty/omitzero (request
// bodies, SENT_BY_WEB, may make any field optional). A field Go types with a
// string enum must be typed as a union of exactly its members, and every
// string-literal union whose name matches a Go string enum must list exactly
// the Go members (plus, optionally, '', the zero value of an unset field).
import ts from 'typescript';
import { describe, expect, it } from 'vitest';
import manifestJSON from './wire-manifest.json';

interface GoField {
  type: string;
  optional?: boolean;
}
interface Manifest {
  structs: Record<string, Record<string, GoField>>;
  enums: Record<string, string[]>;
}
const manifest = manifestJSON as Manifest;

const sources = import.meta.glob<string>('/src/**/*.models.ts', {
  query: '?raw',
  import: 'default',
  eager: true,
});

// GO_NAME pairs a TypeScript model with the Go type it mirrors when the plain
// name does not find it: a renamed type, or one name declared by several Go
// packages. null marks a TypeScript type that shares a Go name but is not that
// Go type on the wire (a browser-side shape).
const GO_NAME: Record<string, string | null> = {
  AgentChatCreateRequest: 'controller.createChatRequest',
  AgentQuestionMetrics: 'question.AgentMetrics',
  AuditQuery: 'fleetapi.ListAuditInput',
  BlameRange: 'provenance.Range',
  ChangeGuide: 'review.Guide',
  ChatSnapshots: 'snapshot.ChatView',
  ChatToolCard: 'protocol.ChatToolPayload',
  CommitStatus: 'controller.commitChecksView',
  ControlResource: 'store.Resource',
  DecisionSummary: 'decision.Summary',
  DeployTarget: 'deploy.TargetView',
  DeployTargetState: 'deploy.Target',
  Device: 'controller.deviceView',
  DiscoveredGuest: 'controller.DiscoveredGuestView',
  DiscoveryApplyItem: 'controller.discoveryApplyItem',
  DiscoveryApplyRequest: 'controller.discoveryApplyRequest',
  DiscoveryIgnoreItem: 'controller.discoveryIgnoreItem',
  EditorAvailability: 'controller.editorAvailability',
  EditorMachine: 'controller.editorMachineView',
  EditorOpenResult: 'controller.editorResult',
  EditorSettings: 'controller.editorSettingsView',
  EditorView: 'controller.editorView',
  Environment: 'deploy.EnvironmentView',
  // The anonymous request body of handleGuestBootstrap.
  GuestBootstrapRequest: null,
  EpicBranch: 'epic.Branch',
  EpicChild: 'epic.ChildView',
  EpicFinal: 'epic.Final',
  EpicIntegration: 'epic.View',
  EpicMerge: 'epic.Merge',
  EpicSync: 'epic.Sync',
  ForgeCheck: 'forge.Check',
  ForgeHost: 'controller.forgeHostResponse',
  FleetAccount: 'controller.AgentAccountView',
  ForkOrigin: 'snapshot.ForkView',
  GitSsh: 'githost/githostapi.SSHView',
  GuestBootstrapResult: 'controller.GuestBootstrapAPIResult',
  GuideRange: 'review.Range',
  GuideRef: 'review.Ref',
  GuideSection: 'review.Section',
  JoinCode: 'machineauth.JoinCodeResponse',
  LoadSample: 'controller.LoadPoint',
  LocalHostInfo: 'controller.LocalHost',
  MachineGPU: 'protocol.GPU',
  MaintenanceParams: 'protocol.MaintenanceMeasure',
  MaintenanceResult: 'maintenance.Result',
  OverrideRequest: 'store.Override',
  PinnedDecision: 'provenance.Decision',
  PlacementLogEntry: 'controller.placementLogView',
  PipelineRun: 'pipeline.RunView',
  PipelineArtifact: 'pipeline.Artifact',
  PipelineStep: 'pipeline.Step',
  PipelineStepTail: 'pipeline/pipelinehttp.StepTail',
  PlacementRejection: 'fleetapi.Rejection',
  PolicyDirective: 'store.Directive',
  QuestionAdoptReplyRequest: 'question.AdoptReplyInput',
  QuestionAdoptReplyResult: 'question.AdoptReplyResult',
  QuestionAdoptResult: 'question.ObservedAdoptResult',
  QuestionMetrics: 'question.Metrics',
  QuestionSettings: 'question.Settings',
  QuestionSettingsUpdate: 'question/questionhttp.settingsPutRequest',
  QuestionView: 'question.View',
  ProvenanceComment: 'provenance.ReviewComment',
  ProvenanceHunk: 'provenance.Hunk',
  ProvenanceMerge: 'provenance.Merge',
  RegistryCounts: 'registry.Counts',
  RegistryProject: 'registry.ProjectView',
  RegistryRepository: 'registry.RepositoryView',
  RegistryTag: 'registry.TagView',
  Repo: 'controller.repoView',
  RepoMirror: 'githost.MirrorView',
  RepoSnapshot: 'snapshot.RepoView',
  ReviewComment: 'review.Comment',
  ReviewDecisionResult: 'review.DecisionView',
  ReviewFileResult: 'review.FileResult',
  ReviewHead: 'review.Head',
  ReviewRepoDiff: 'review.RepoDiff',
  ReviewRound: 'review.Round',
  ReviewSubject: 'review.Subject',
  ReviewView: 'review.View',
  RunbookCard: 'runbook.Card',
  RunbookScript: 'runbook.Script',
  SSHBootstrapStage: 'protocol.GuestBootstrapStage',
  // Its params are decoded by kind, outside maintenance.Change's JSON fields.
  ScheduleChange: null,
  SeenFile: 'review.Seen',
  SessionDefaults: 'controller.SessionDefaultsResult',
  SnapshotDiff: 'snapshot.DiffView',
  SnapshotFile: 'snapshot.FileView',
  SshKey: 'githost.SSHKey',
  StallSettings: 'stall.Settings',
  StepReport: 'protocol.RunbookStepReport',
  TaskActionResult: 'fleetapi.ActionResult',
  TaskCheckout: 'store.TaskCheckout',
  TerminalScrollback: 'protocol.PtyScrollbackResult',
  ToolCallDetail: 'controller.toolCallDetail',
  ToolFileSnapshot: 'protocol.AgentToolFile',
  TurnSnapshots: 'snapshot.TurnView',
  UserRequest: 'controller.UserRequestView',
  Veto: 'controller.VetoView',
  Worker: 'fleetapi.WorkerStatusView',
  WorkerHeadroom: 'capacity.Headroom',
  WorkerRestart: 'fleetapi.WorkerRestartView',
  WorkerSpool: 'protocol.SpoolStatus',
  WorkerWakeLock: 'fleetapi.WorkerWakeLockView',
};

// SENT_BY_WEB lists request bodies: Go decodes a missing field as its zero
// value, so the TypeScript type may mark any field optional and leave fields
// out; it must not add a field Go does not read.
const SENT_BY_WEB = new Set([
  'AgentChatCreateRequest',
  'AuditQuery',
  'AutopilotPolicyUpdate',
  'CreateSubscriptionRequest',
  'DiscoveryApplyItem',
  'DiscoveryApplyRequest',
  'DiscoveryIgnoreItem',
  'ImportSubscriptionRequest',
  'OverrideRequest',
  'QuestionSettingsUpdate',
  'UpdateSubscriptionRequest',
  'UpsertAgentProfileRequest',
]);

// UNREAD lists the Go fields a TypeScript model leaves out on purpose, by
// model, because the web never receives or reads them. Every other Go field must
// be declared, so a field Go adds fails here until the model mirrors it or lists
// it.
const UNREAD: Record<string, string[]> = {
  // Shed evidence feeds the hub's memory-pressure accounting; the card shows message.
  AgentChatError: ['shed'],
  // Worker-to-hub detail of issue-backed runs, recorded on the task, not the transcript.
  AgentChatEvent: ['checkouts', 'digest', 'job', 'subagent'],
  // Image bytes travel worker to hub; the web loads an image by id.
  AgentImage: ['data'],
  // keepToolDetail strips these from the broadcast event; the web reads them from
  // GET .../tool-calls/{id}/detail.
  AgentToolCall: ['files', 'full_input', 'full_input_truncated'],
  // handlePlacementLog blanks it; detail carries it decoded.
  PlacementLogEntry: ['detail_json'],
  // Run.View blanks digest_json (digest_text carries it); requires is the
  // dispatcher's; the runs dialog does not show images.
  PipelineRun: ['digest_json', 'images', 'requires'],
  // Script contents go to syred only (stripContent drops them from views).
  RunbookScript: ['content'],
  // Decrypted secrets travel in runbook.apply only, never to the web.
  RunbookTofu: ['secrets'],
  // Set on runbook.step reports from syred only.
  StepReport: ['application_id'],
};

interface TsMember {
  optional: boolean;
  type: ts.TypeNode | undefined;
}
interface TsDecl {
  file: string;
  name: string;
  node: ts.InterfaceDeclaration | ts.TypeAliasDeclaration;
}

const decls = new Map<string, TsDecl[]>();
const consts = new Map<string, Map<string, ts.Expression>>();
for (const [file, text] of Object.entries(sources)) {
  const sf = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true);
  for (const st of sf.statements) {
    if (ts.isInterfaceDeclaration(st) || ts.isTypeAliasDeclaration(st)) {
      const list = decls.get(st.name.text) ?? [];
      list.push({ file, name: st.name.text, node: st });
      decls.set(st.name.text, list);
    } else if (ts.isVariableStatement(st)) {
      const fileConsts = consts.get(file) ?? new Map<string, ts.Expression>();
      for (const v of st.declarationList.declarations) {
        if (ts.isIdentifier(v.name) && v.initializer) fileConsts.set(v.name.text, v.initializer);
      }
      consts.set(file, fileConsts);
    }
  }
}

function propName(name: ts.PropertyName): string {
  if (ts.isIdentifier(name) || ts.isStringLiteral(name) || ts.isNumericLiteral(name)) return name.text;
  return name.getText();
}

function literalsOf(node: ts.TypeNode | undefined): string[] {
  if (!node) return [];
  const parts = ts.isUnionTypeNode(node) ? node.types : [node];
  return parts.flatMap((p) => (ts.isLiteralTypeNode(p) && ts.isStringLiteral(p.literal) ? [p.literal.text] : []));
}

// membersOfType resolves an object type to its members, following references to
// other model declarations, intersections, extends clauses and the
// Omit/Pick/Partial/Required utility types. It returns undefined for a type it
// cannot resolve.
function membersOfType(node: ts.TypeNode, file: string, depth = 0): Map<string, TsMember> | undefined {
  if (depth > 10) return undefined;
  if (ts.isTypeLiteralNode(node)) return membersOfList(node.members);
  if (ts.isParenthesizedTypeNode(node)) return membersOfType(node.type, file, depth + 1);
  if (ts.isIntersectionTypeNode(node)) {
    const out = new Map<string, TsMember>();
    for (const t of node.types) {
      const m = membersOfType(t, file, depth + 1);
      if (!m) return undefined;
      for (const [k, v] of m) out.set(k, v);
    }
    return out;
  }
  if (ts.isTypeReferenceNode(node)) return membersOfRef(node.typeName.getText(), node.typeArguments ?? [], file, depth + 1);
  return undefined;
}

// membersOfRef resolves a named type (with its type arguments) to its members.
function membersOfRef(
  ref: string,
  args: readonly ts.TypeNode[],
  file: string,
  depth: number,
): Map<string, TsMember> | undefined {
  if ((ref === 'Omit' || ref === 'Pick') && args.length === 2) {
    const base = membersOfType(args[0], file, depth + 1);
    if (!base) return undefined;
    const keys = new Set(literalsOf(args[1]));
    return new Map([...base].filter(([k]) => keys.has(k) === (ref === 'Pick')));
  }
  if ((ref === 'Partial' || ref === 'Required') && args.length === 1) {
    const base = membersOfType(args[0], file, depth + 1);
    if (!base) return undefined;
    return new Map([...base].map(([k, v]) => [k, { ...v, optional: ref === 'Partial' }]));
  }
  const target = pickDecl(ref, file);
  return target ? membersOfDecl(target, depth + 1) : undefined;
}

function membersOfList(members: ts.NodeArray<ts.TypeElement>): Map<string, TsMember> {
  const out = new Map<string, TsMember>();
  for (const m of members) {
    if (ts.isPropertySignature(m)) out.set(propName(m.name), { optional: !!m.questionToken, type: m.type });
  }
  return out;
}

function membersOfDecl(d: TsDecl, depth = 0): Map<string, TsMember> | undefined {
  if (ts.isTypeAliasDeclaration(d.node)) return membersOfType(d.node.type, d.file, depth);
  const out = new Map<string, TsMember>();
  for (const h of d.node.heritageClauses ?? []) {
    for (const t of h.types) {
      const base = membersOfRef(t.expression.getText(), t.typeArguments ?? [], d.file, depth + 1);
      if (!base) return undefined;
      for (const [k, v] of base) out.set(k, v);
    }
  }
  for (const [k, v] of membersOfList(d.node.members)) out.set(k, v);
  return out;
}

// pickDecl finds a declaration by name, preferring the one in the same file.
function pickDecl(name: string, file: string): TsDecl | undefined {
  const list = decls.get(name);
  if (!list) return undefined;
  return list.find((d) => d.file === file) ?? list[0];
}

const goByName = new Map<string, string[]>();
for (const key of [...Object.keys(manifest.structs), ...Object.keys(manifest.enums)]) {
  const name = key.slice(key.lastIndexOf('.') + 1);
  goByName.set(name, [...(goByName.get(name) ?? []), key]);
}

// featureOf returns the feature directory of a model file ("deploy" for
// /src/features/deploy/deploy.models.ts), or undefined for a core model.
function featureOf(file: string): string | undefined {
  return /^\/src\/features\/([^/]+)\//.exec(file)?.[1];
}
const features = new Set(Object.keys(sources).flatMap((f) => featureOf(f) ?? []));

// goKeyFor returns the Go type a TypeScript declaration mirrors: the GO_NAME
// entry, else the Go type of the same name. A feature's model prefers its own Go
// package and never matches another feature's package.
function goKeyFor(d: TsDecl, kind: 'structs' | 'enums'): string | undefined | { ambiguous: string[] } {
  if (d.name in GO_NAME) {
    const k = GO_NAME[d.name];
    return k && k in manifest[kind] ? k : undefined;
  }
  let keys = (goByName.get(d.name) ?? []).filter((k) => k in manifest[kind]);
  const feature = featureOf(d.file);
  // A Go package belongs to the feature named by its first path segment
  // ("deploy/deployhttp" is deploy's).
  const pkgOf = (k: string) => k.slice(0, k.lastIndexOf('.')).split('/')[0];
  if (feature && keys.some((k) => pkgOf(k) === feature)) keys = keys.filter((k) => pkgOf(k) === feature);
  keys = keys.filter((k) => pkgOf(k) === feature || !features.has(pkgOf(k)));
  if (keys.length === 1) return keys[0];
  if (keys.length > 1) return { ambiguous: keys };
  return undefined;
}

function stripNullish(node: ts.TypeNode): ts.TypeNode[] {
  if (ts.isParenthesizedTypeNode(node)) return stripNullish(node.type);
  const parts = ts.isUnionTypeNode(node) ? [...node.types] : [node];
  return parts.filter(
    (p) =>
      !(ts.isLiteralTypeNode(p) && p.literal.kind === ts.SyntaxKind.NullKeyword) &&
      p.kind !== ts.SyntaxKind.UndefinedKeyword,
  );
}

// constValues reads the string values of a `const X = [...] as const` array or
// `const X = {...} as const` object in a model file.
function constValues(name: string, file: string): Set<string> | undefined {
  const init = (consts.get(file) ?? new Map<string, ts.Expression>()).get(name);
  if (!init) return undefined;
  let e = init;
  while (ts.isAsExpression(e) || ts.isSatisfiesExpression(e)) e = e.expression;
  const values: ts.Expression[] = ts.isArrayLiteralExpression(e)
    ? [...e.elements]
    : ts.isObjectLiteralExpression(e)
      ? e.properties.flatMap((p) => (ts.isPropertyAssignment(p) ? [p.initializer] : []))
      : [];
  const out = new Set<string>();
  for (const v of values) {
    if (ts.isStringLiteral(v)) out.add(v.text);
    else return undefined;
  }
  return out;
}

// resolveLiterals resolves a type to the string literals it allows, following
// aliases and `(typeof X)[number]` / `(typeof X)[keyof typeof X]` over const
// arrays and objects. It returns undefined for a type that admits any other
// value (string, a number, an object).
function resolveLiterals(node: ts.TypeNode, file: string, depth = 0): Set<string> | undefined {
  if (depth > 10) return undefined;
  const out = new Set<string>();
  for (const p of stripNullish(node)) {
    let part: Set<string> | undefined;
    if (ts.isLiteralTypeNode(p) && ts.isStringLiteral(p.literal)) part = new Set([p.literal.text]);
    else if (ts.isTypeReferenceNode(p) && !p.typeArguments) {
      const d = pickDecl(p.typeName.getText(), file);
      if (d && ts.isTypeAliasDeclaration(d.node)) part = resolveLiterals(d.node.type, d.file, depth + 1);
    } else if (ts.isIndexedAccessTypeNode(p)) {
      let obj = p.objectType;
      if (ts.isParenthesizedTypeNode(obj)) obj = obj.type;
      if (ts.isTypeQueryNode(obj)) part = constValues(obj.exprName.getText(), file);
    }
    if (!part) return undefined;
    for (const v of part) out.add(v);
  }
  return out;
}

// sameSet compares a TypeScript union with Go enum members. The union may also
// list '', the zero value Go sends for an unset field.
function sameSet(a: Set<string>, b: string[]): boolean {
  const union = new Set([...a].filter((v) => v !== '' || b.includes('')));
  return union.size === b.length && b.every((v) => union.has(v));
}

// enumFieldProblem checks that a field Go types with a string enum is typed in
// TypeScript as a union of exactly the Go members.
function enumFieldProblem(goType: string, tsType: ts.TypeNode | undefined, file: string): string | undefined {
  let t = goType.replace(/^\*/, '');
  let list = false;
  if (t.startsWith('[]')) {
    list = true;
    t = t.slice(2);
  }
  const members = manifest.enums[t];
  if (!members || !tsType) return undefined;
  let elem = tsType;
  if (list) {
    const parts = stripNullish(tsType);
    const p = parts[0];
    if (parts.length === 1 && ts.isArrayTypeNode(p)) elem = p.elementType;
    else if (parts.length === 1 && ts.isTypeReferenceNode(p) && p.typeName.getText() === 'Array' && p.typeArguments?.length === 1)
      elem = p.typeArguments[0];
    else return `is ${tsType.getText()}, should be a list of the ${t} union`;
  }
  const lits = resolveLiterals(elem, file);
  if (!lits) return `is ${tsType.getText()}, should be the ${t} union (${members.join(' | ')})`;
  if (!sameSet(lits, members))
    return `is ${tsType.getText()} (${[...lits].sort().join(' | ')}), Go ${t} is ${members.join(' | ')}`;
  return undefined;
}

function shortFile(file: string): string {
  return file.replace(/^\/src\//, '');
}

function structProblems(): string[] {
  const out: string[] = [];
  for (const list of decls.values()) {
    for (const d of list) {
      if (ts.isTypeAliasDeclaration(d.node) && resolveLiterals(d.node.type, d.file)) continue;
      const key = goKeyFor(d, 'structs');
      if (key === undefined) continue;
      const where = `${shortFile(d.file)} ${d.name}`;
      if (typeof key !== 'string') {
        out.push(`${where}: ambiguous Go type ${key.ambiguous.join(', ')}; add it to GO_NAME`);
        continue;
      }
      const tsFields = membersOfDecl(d);
      if (!tsFields) {
        out.push(`${where}: cannot resolve its members`);
        continue;
      }
      const go = manifest.structs[key];
      const sent = SENT_BY_WEB.has(d.name);
      for (const [name, f] of Object.entries(go)) {
        const m = tsFields.get(name);
        if (!m) {
          if (!sent && !UNREAD[d.name]?.includes(name)) out.push(`${where}.${name}: missing (Go ${key} sends it)`);
          continue;
        }
        if (UNREAD[d.name]?.includes(name)) out.push(`${where}.${name}: declared, but listed in UNREAD`);
        if (!sent && !!f.optional !== m.optional)
          out.push(`${where}.${name}: ${m.optional ? 'optional' : 'required'}, Go ${key} ${f.optional ? 'omits it when empty' : 'always sends it'}`);
        const p = enumFieldProblem(f.type, m.type, d.file);
        if (p) out.push(`${where}.${name}: ${p}`);
      }
      for (const name of tsFields.keys()) {
        if (!(name in go)) out.push(`${where}.${name}: not in Go ${key}`);
      }
      for (const name of UNREAD[d.name] ?? []) {
        if (!(name in go)) out.push(`${where}: UNREAD lists ${name}, which Go ${key} does not have`);
      }
    }
  }
  return out.sort();
}

function enumProblems(): string[] {
  const out: string[] = [];
  for (const list of decls.values()) {
    for (const d of list) {
      if (!ts.isTypeAliasDeclaration(d.node)) continue;
      const lits = resolveLiterals(d.node.type, d.file);
      if (!lits) continue;
      const key = goKeyFor(d, 'enums');
      if (key === undefined) continue;
      const where = `${shortFile(d.file)} ${d.name}`;
      if (typeof key !== 'string') {
        out.push(`${where}: ambiguous Go enum ${key.ambiguous.join(', ')}; add it to GO_NAME`);
        continue;
      }
      const want = manifest.enums[key];
      const missing = want.filter((v) => !lits.has(v));
      const extra = [...lits].filter((v) => v !== '' && !want.includes(v));
      if (missing.length) out.push(`${where}: lacks ${missing.join(', ')} (Go ${key})`);
      if (extra.length) out.push(`${where}: has ${extra.join(', ')}, not in Go ${key}`);
    }
  }
  return out.sort();
}

describe('wire manifest', () => {
  it('reads the Go manifest and the TypeScript models', () => {
    expect(manifest.enums['controller.QueueWaitReason']).toContain('held');
    expect(decls.has('QueueItem')).toBe(true);
  });

  it('names only real types in its tables', () => {
    const stale: string[] = [];
    for (const [name, key] of Object.entries(GO_NAME)) {
      if (!decls.has(name)) stale.push(`GO_NAME ${name}: no such TypeScript model`);
      if (key && !(key in manifest.structs) && !(key in manifest.enums)) stale.push(`GO_NAME ${name}: no Go type ${key}`);
    }
    for (const name of [...SENT_BY_WEB, ...Object.keys(UNREAD)]) {
      if (!decls.has(name)) stale.push(`${name}: no such TypeScript model`);
    }
    expect(stale).toEqual([]);
  });

  it('TypeScript models declare the fields Go sends', () => {
    expect(structProblems()).toEqual([]);
  });

  it('TypeScript unions list the members of the Go enums', () => {
    expect(enumProblems()).toEqual([]);
  });
});
