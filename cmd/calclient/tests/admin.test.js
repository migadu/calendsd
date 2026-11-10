// Unit tests for the pure helpers of the quota console (web/admin/admin.js).
// The page itself needs a browser and calclient's /admin/api/, which is
// tested from the Go side (cmd/calclient/admin_test.go).

import test from 'node:test';
import assert from 'node:assert/strict';
import { formatBytes, limitText, usageLevel, loginOf } from '../web/admin/admin.js';

const MB = 1024 * 1024;

test('formatBytes: one decimal, 1 KB = 1024 bytes, no trailing .0', () => {
  assert.equal(formatBytes(0), '0 KB');
  assert.equal(formatBytes(512), '0.5 KB');
  assert.equal(formatBytes(50 * MB), '50 MB');
  assert.equal(formatBytes(18.2 * MB), '18.2 MB');
  assert.equal(formatBytes(MB - 1), '1 MB');
  assert.equal(formatBytes(3 * 1024 * MB), '3 GB');
  assert.equal(formatBytes(undefined), '0 KB');
  assert.equal(formatBytes(-1), '0 KB');
});

test('limitText: zero is unlimited', () => {
  assert.equal(limitText(0), 'unlimited');
  assert.equal(limitText(100 * MB), '100 MB');
});

test('usageLevel: unlimited, ok, warn from 80%, full at the limit', () => {
  assert.equal(usageLevel({ unlimited: true, usedBytes: 5, limitBytes: 0 }), 'unlimited');
  assert.equal(usageLevel({ usedBytes: 10, limitBytes: 100 }), 'ok');
  assert.equal(usageLevel({ usedBytes: 79, limitBytes: 100 }), 'ok');
  assert.equal(usageLevel({ usedBytes: 80, limitBytes: 100 }), 'warn');
  assert.equal(usageLevel({ usedBytes: 100, limitBytes: 100 }), 'full');
  assert.equal(usageLevel({ usedBytes: 120, limitBytes: 100 }), 'full');
});

test('loginOf strips the principal prefix', () => {
  assert.equal(loginOf('principals/alice@example.org'), 'alice@example.org');
  assert.equal(loginOf('alice@example.org'), 'alice@example.org');
  assert.equal(loginOf(undefined), '');
});
