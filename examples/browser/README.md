# Browser Probe

This example contains the Cloudprober configuration and Playwright test spec
powering the live demo at
[browser-probe-demo.cloudprober.org](https://browser-probe-demo.cloudprober.org/artifacts/website_e2e/).

## Files

- [`cloudprober.cfg`](cloudprober.cfg) -- Configures the `website_e2e` browser
  probe against `cloudprober.org` with step-level metrics, screenshots, traces,
  and the built-in artifacts viewer.
- [`tests/cloudprober-site.spec.ts`](tests/cloudprober-site.spec.ts) --
  Playwright test that loads the homepage and navigates to the docs, using
  `process.env.target_name` injected by Cloudprober and `test.step()` blocks
  for per-step latency and status metrics.

## Running with Docker

The `cloudprober/cloudprober:latest-pw` image ships with Playwright and
Chromium pre-installed. From this directory:

```bash
docker run --rm \
  -v $(pwd)/cloudprober.cfg:/etc/cloudprober.cfg \
  -v $(pwd)/tests:/tests \
  -v /tmp/artifacts:/artifacts \
  -p 9313:9313 \
  cloudprober/cloudprober:latest-pw
```

Once running, open:

- Status: `http://localhost:9313/status`
- Artifacts Viewer: `http://localhost:9313/artifacts/website_e2e/`
- Prometheus Metrics: `http://localhost:9313/metrics`

If running Cloudprober directly on your host instead of Docker, update
`test_dir` in `cloudprober.cfg` to point to your local `tests/` directory (and
`local_storage.dir` to a writable directory).

See the [Browser Probe documentation](https://cloudprober.org/docs/how-to/browser-probe/)
for full configuration options and cloud storage backends.
