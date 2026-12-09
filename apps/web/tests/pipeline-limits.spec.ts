import { expect, test, type Page } from '@playwright/test';

// Browser-only: the API is mocked. The builder shows this deployment's size
// limits and blocks Save, Activate and Run on a draft over any of them.
const definition = {
  id: 'limits-pipeline', name: 'Limits pipeline', version: 1, tenantId: 't1', trigger: { type: 'manual' },
  nodes: [
    { id: 'source', type: 'source', activityType: 'http.fetch', label: 'Read orders', config: { url: 'https://fixture.example/orders' },
      ingestion: { mode: 'backfill', pageSize: 500 } },
    { id: 'sink', type: 'sink', activityType: 'sink.postgres', label: 'Write orders', config: { table: 'orders' } },
  ],
  edges: [{ id: 'source-sink', source: 'source', target: 'sink' }],
};

async function mockApi(page: Page, limits: Record<string, number>) {
  await page.route('**/api/**', async route => {
    const path = new URL(route.request().url()).pathname;
    let body: unknown;
    if (path === '/api/pipelines/limits') body = limits;
    else if (path === '/api/pipelines/p1') body = { id: 'p1', version: 1, status: 'inactive', environment: 'test', definition };
    else if (path === '/api/auth/refresh' || path === '/api/auth/me') body = { accessToken: 'fixture', user: { id: 'u1', email: 'qa@example.com', role: 'owner', tenant_id: 't1' } };
    else if (path === '/api/connectors/catalog') body = { catalog: definition.nodes.map(node => ({ activityType: node.activityType, nodeType: node.type, label: node.label, fields: [], supportsIngestion: node.type === 'source' })) };
    else if (path === '/api/edition') body = { features: {}, availability: {} };
    else if (path === '/api/pipelines/lineage/workspace') body = { nodes: [], edges: [] };
    else if (path === '/api/pipelines' || path === '/api/connectors') body = [];
    else return route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: `Unmocked fixture route: ${path}` }) });
    return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
  });
}

const limits = { maxNodes: 500, maxEdges: 1000, maxFanout: 50, maxConfigBytes: 65536, maxParallelNodes: 100, maxPageSize: 100000 };

test('the builder shows node and edge usage against the limits', async ({ page }) => {
  await mockApi(page, limits);
  await page.goto('/?pipeline=p1');
  const usage = page.getByText('2 / 500 nodes · 1 / 1000 edges');
  await expect(usage).toBeVisible();
  await expect(usage).toHaveAttribute('title', /Limits for this workspace: 500 nodes, 1000 edges, 50 outgoing edges per node/);
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeEnabled();
});

test('a draft over a limit cannot be saved and says which limit', async ({ page }) => {
  await mockApi(page, { ...limits, maxNodes: 1, maxPageSize: 100 });
  await page.goto('/?pipeline=p1');
  await expect(page.getByText('2 / 1 nodes · 1 / 1000 edges')).toBeVisible();
  await expect(page.locator('#pipeline-action-status')).toHaveText("Pipeline has 2 nodes, over this workspace's limit of 1.");
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled();
  await expect(page.getByRole('button', { name: 'Run', exact: true })).toBeDisabled();
});
