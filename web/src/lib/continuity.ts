import type {
  ContextDecision, ContextDecisionScope, ContextInputRecord, RecordContextDecisionRequest,
} from '../generated/protocol';

interface ScopedRule {
  taskId: string;
  scope: ContextDecisionScope;
  ruleId: string;
}

// Match the Hub's normalized four-part key, including the task default.
export function decisionKeyParts({ taskId, scope, ruleId }: ScopedRule) {
  return [scope.task?.trim() || taskId, scope.artifact, scope.condition, ruleId]
    .map((value) => value?.trim().toLowerCase() || '');
}

export function decisionKey(rule: ScopedRule) {
  return JSON.stringify(decisionKeyParts(rule));
}

export function humanQuotes(inputs: ContextInputRecord[]) {
  return inputs.flatMap((input) => {
    if (!input.attemptId || input.actorKind !== 'human' || !input.hasVerifiedHuman ||
        (input.provenance !== 'human_direct' && input.provenance !== 'human_annotation')) return [];
    return input.parts.filter((part) => part.trusted && part.kind === 'human').map((part) => ({
      inputId: input.inputId,
      partId: part.partId,
      // Whole trusted segments already carry their raw UTF-8 byte offsets and digest.
      quote: {
        ref: 'turn/' + input.inputId, rangeBytes: [part.startByte, part.endByte],
        sha256: part.sha256, excerpt: part.text,
      },
    }));
  });
}

export function confirmDecision(
  candidate: ContextDecision, replaced: ContextDecision | undefined, source?: ReturnType<typeof humanQuotes>[number],
): RecordContextDecisionRequest {
  const { ruleId, scope, change, effect } = candidate;
  return { ruleId, scope, change, effect, ...(replaced && { replaces: [replaced.id] }), ...source };
}

export function releaseDecision({ ruleId, scope }: ContextDecision, summary: string): RecordContextDecisionRequest {
  return { ruleId, scope, change: 'release', effect: { summary: summary.trim() } };
}
