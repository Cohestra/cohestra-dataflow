import type { PipelineDefinition } from '@dataflow/shared';
import type { ValidationError } from './validatePipeline';

// This deployment's pipeline size limits (GET /api/pipelines/limits); 0 means
// unlimited. The API rejects saving, activating or running a pipeline over any
// of them, so the builder shows them and checks the draft the same way.
export interface PipelineLimits {
  maxNodes: number;
  maxEdges: number;
  maxFanout: number;
  maxConfigBytes: number;
  maxParallelNodes: number;
  maxPageSize: number;
}

const over = (value: number, limit: number) => limit > 0 && value > limit;

// Size of a node's config as the API measures it: Go's json.Marshal output in
// UTF-8, which escapes <, > and & as \u003c (6 bytes) and U+2028/U+2029 as
// \u2028 (6 bytes instead of 3).
export function configBytes(config: unknown): number {
  const json = JSON.stringify(config ?? null) ?? 'null';
  let bytes = new TextEncoder().encode(json).length;
  for (const ch of json) {
    if (ch === '<' || ch === '>' || ch === '&') bytes += 5;
    else if (ch === '\u2028' || ch === '\u2029') bytes += 3;
  }
  return bytes;
}

// Mirrors validatePipelineLimits in apps/workflow-go/internal/api/routes_pipelines.go.
export function pipelineLimitErrors(def: Pick<PipelineDefinition, 'nodes' | 'edges' | 'concurrency'>, limits: PipelineLimits | null): ValidationError[] {
  if (!limits) return [];
  const errs: ValidationError[] = [];
  if (over(def.nodes.length, limits.maxNodes))
    errs.push({ type: 'LIMIT_NODES', message: `Pipeline has ${def.nodes.length} nodes, over this workspace's limit of ${limits.maxNodes}.` });
  if (over(def.edges.length, limits.maxEdges))
    errs.push({ type: 'LIMIT_EDGES', message: `Pipeline has ${def.edges.length} edges, over this workspace's limit of ${limits.maxEdges}.` });
  const fanout = new Map<string, number>();
  for (const edge of def.edges) fanout.set(edge.source, (fanout.get(edge.source) ?? 0) + 1);
  for (const [nodeId, count] of fanout) {
    if (over(count, limits.maxFanout)) {
      const label = def.nodes.find(n => n.id === nodeId)?.label || nodeId;
      errs.push({ type: 'LIMIT_FANOUT', message: `"${label}" has ${count} outgoing edges, over the limit of ${limits.maxFanout}.`, nodeId });
    }
  }
  for (const node of def.nodes) {
    const label = node.label || node.id;
    const bytes = configBytes(node.config);
    if (over(bytes, limits.maxConfigBytes))
      errs.push({ type: 'LIMIT_CONFIG_BYTES', message: `"${label}" settings are ${bytes} bytes, over the limit of ${limits.maxConfigBytes}.`, nodeId: node.id });
    const pageSize = node.ingestion?.pageSize ?? 0;
    if (over(pageSize, limits.maxPageSize))
      errs.push({ type: 'LIMIT_PAGE_SIZE', message: `"${label}" page size ${pageSize} is over the limit of ${limits.maxPageSize}.`, nodeId: node.id });
  }
  const parallel = def.concurrency?.maxParallelNodes ?? 0;
  if (over(parallel, limits.maxParallelNodes))
    errs.push({ type: 'LIMIT_PARALLEL', message: `Max parallel nodes ${parallel} is over the limit of ${limits.maxParallelNodes}.` });
  return errs;
}

// "12 / 500 nodes · 11 / 1000 edges", and whether either is at 90% or more.
export function pipelineUsage(nodes: number, edges: number, limits: PipelineLimits | null) {
  const part = (count: number, limit: number, noun: string) => limit > 0 ? `${count} / ${limit} ${noun}s` : `${count} ${noun}${count === 1 ? '' : 's'}`;
  const near = (count: number, limit: number) => limit > 0 && count >= limit * 0.9;
  return {
    text: `${part(nodes, limits?.maxNodes ?? 0, 'node')} · ${part(edges, limits?.maxEdges ?? 0, 'edge')}`,
    nearLimit: Boolean(limits) && (near(nodes, limits!.maxNodes) || near(edges, limits!.maxEdges)),
  };
}

// Every limit, for a tooltip: "Limits: 500 nodes, 1000 edges, ...".
export function describeLimits(limits: PipelineLimits | null): string {
  if (!limits) return '';
  const parts = [
    [limits.maxNodes, 'nodes'], [limits.maxEdges, 'edges'], [limits.maxFanout, 'outgoing edges per node'],
    [limits.maxConfigBytes, 'bytes of settings per node'], [limits.maxPageSize, 'rows per source page'],
    [limits.maxParallelNodes, 'nodes running in parallel'],
  ].filter(([limit]) => (limit as number) > 0).map(([limit, noun]) => `${limit} ${noun}`);
  return parts.length ? `Limits for this workspace: ${parts.join(', ')}.` : '';
}
