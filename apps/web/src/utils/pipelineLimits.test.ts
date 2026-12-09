import * as assert from 'node:assert/strict';
import { configBytes, describeLimits, pipelineLimitErrors, pipelineUsage, type PipelineLimits } from './pipelineLimits';

const limits: PipelineLimits = { maxNodes: 3, maxEdges: 3, maxFanout: 2, maxConfigBytes: 64, maxParallelNodes: 4, maxPageSize: 100 };
const node = (id: string, extra: Record<string, unknown> = {}) => ({ id, type: 'transform', activityType: 'transform.map', config: {}, ...extra }) as any;
const chain = (n: number) => ({
  nodes: Array.from({ length: n }, (_, i) => node(`n${i}`)),
  edges: Array.from({ length: Math.max(0, n - 1) }, (_, i) => ({ id: `e${i}`, source: `n${i}`, target: `n${i + 1}` })) as any,
});
const types = (def: any) => pipelineLimitErrors(def, limits).map(e => e.type);

// At each limit passes; one over fails with the matching error (as the API does).
assert.deepEqual(types(chain(3)), []);
assert.deepEqual(types(chain(4)), ['LIMIT_NODES']); // 3 edges is at the edge limit
assert.deepEqual(types({ nodes: chain(3).nodes, edges: [...chain(3).edges, { id: 'x', source: 'n0', target: 'n2' }, { id: 'y', source: 'n1', target: 'n2' }] }), ['LIMIT_EDGES']);
const fan = (targets: number) => ({
  nodes: [node('root'), ...Array.from({ length: targets }, (_, i) => node(`t${i}`))],
  edges: Array.from({ length: targets }, (_, i) => ({ id: `e${i}`, source: 'root', target: `t${i}` })) as any,
});
assert.deepEqual(pipelineLimitErrors(fan(2), { ...limits, maxNodes: 10 }), []);
assert.deepEqual(pipelineLimitErrors(fan(3), { ...limits, maxNodes: 10 }).map(e => [e.type, e.nodeId]), [['LIMIT_FANOUT', 'root']]);
// {"v":"..."} is 8 bytes around the value, matching the Go test.
const withConfig = (bytes: number) => ({ nodes: [node('n', { config: { v: 'x'.repeat(bytes - 8) } })], edges: [] });
assert.deepEqual(types(withConfig(64)), []);
assert.deepEqual(types(withConfig(65)), ['LIMIT_CONFIG_BYTES']);
assert.deepEqual(types({ nodes: [node('n', { ingestion: { mode: 'backfill', pageSize: 100 } })], edges: [] }), []);
assert.deepEqual(types({ nodes: [node('n', { ingestion: { mode: 'backfill', pageSize: 101 } })], edges: [] }), ['LIMIT_PAGE_SIZE']);
assert.deepEqual(types({ ...chain(1), concurrency: { maxParallelNodes: 4 } }), []);
assert.deepEqual(types({ ...chain(1), concurrency: { maxParallelNodes: 5 } }), ['LIMIT_PARALLEL']);

// 0 is unlimited, and no limits loaded means nothing to check.
assert.deepEqual(pipelineLimitErrors(chain(50), { ...limits, maxNodes: 0, maxEdges: 0 }), []);
assert.deepEqual(pipelineLimitErrors(chain(50), null), []);

// Byte counts follow Go's json.Marshal: UTF-8, HTML characters escaped.
assert.equal(configBytes({}), 2);
assert.equal(configBytes(undefined), 4); // null
assert.equal(configBytes({ v: 'é' }), 10); // {"v":"é"} with é as 2 bytes
assert.equal(configBytes({ v: '<&>' }), 26); // each escaped to < etc.
assert.equal(configBytes({ v: '\u2028' }), 14);

assert.deepEqual(pipelineUsage(2, 1, limits), { text: '2 / 3 nodes · 1 / 3 edges', nearLimit: false });
assert.equal(pipelineUsage(3, 1, limits).nearLimit, true);
assert.deepEqual(pipelineUsage(2, 1, null), { text: '2 nodes · 1 edge', nearLimit: false });
assert.equal(describeLimits({ ...limits, maxFanout: 0 }), 'Limits for this workspace: 3 nodes, 3 edges, 64 bytes of settings per node, 100 rows per source page, 4 nodes running in parallel.');
assert.equal(describeLimits(null), '');

console.log('pipelineLimits tests passed');
