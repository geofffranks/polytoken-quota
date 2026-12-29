// Exercise the actual read-only Herdr parsers with synthetic CLI output.
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';

const [generator, parserPath] = process.argv.slice(2);
if (!generator || !parserPath) throw new Error('usage: node check-herdr.mjs GENERATOR HERDR_ENVELOPE_JS');
const { parseQuotaStatus, parseDoctorOutput } = await import(pathToFileURL(parserPath).href);
for (const health of ['healthy', 'degraded']) {
  const status = spawnSync(generator, [health, 'status'], { encoding: 'utf8' });
  const doctor = spawnSync(generator, [health, 'doctor'], { encoding: 'utf8' });
  assert.equal(status.status, 0);
  assert.equal(doctor.status, health === 'healthy' ? 0 : 1);
  const parsedStatus = parseQuotaStatus(status.stdout, status.status);
  const parsedDoctor = parseDoctorOutput(doctor.stdout, doctor.status);
  assert.equal(parsedStatus.ok, true);
  assert.equal(parsedStatus.snapshot.exit_code, status.status);
  assert.equal(parsedStatus.snapshot.providers.length, 1);
  assert.equal(parsedStatus.snapshot.providers[0].provider, 'alpha');
  assert.equal(parsedStatus.snapshot.providers[0].status, health === 'healthy' ? 'available' : 'unavailable');
  assert.equal(parsedStatus.snapshot.problem, health === 'degraded');
  assert.deepEqual(parsedStatus.snapshot.pending_targets, health === 'healthy' ? [] : ['global']);
  assert.equal(parsedDoctor.ok, true);
  assert.equal(parsedDoctor.report.exit_code, doctor.status);
  assert.equal(parsedDoctor.report.actionable, health === 'degraded');
  if (health === 'healthy') assert.deepEqual(parsedDoctor.report.findings, []);
  else {
    assert.equal(parsedDoctor.report.findings.length, 1);
    assert.equal(parsedDoctor.report.findings[0].code, 'quota-stale-snapshot');
    assert.equal(parsedDoctor.report.findings[0].message, 'provider alpha snapshot is stale');
    assert.equal(parsedDoctor.report.findings[0].severity, 'warning');
  }
  // Both consumers must retain valid partial JSON even with nonzero exits.
  assert.equal(parseQuotaStatus(status.stdout, 2).snapshot.exit_code, 2);
  assert.equal(parseDoctorOutput(doctor.stdout, 1).report.exit_code, 1);
}
console.log('Herdr synthetic CLI parser checks passed');
