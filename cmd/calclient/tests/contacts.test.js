// Unit tests for the contact editor model (web/shared/store/contacts.js): what
// a stored card keeps when it is saved back through buildVCard.

import test from 'node:test';
import assert from 'node:assert/strict';
import * as ical from '../web/shared/ical.js';
import { contactFromCard } from '../web/shared/store/contacts.js';

// review-2026-12 W8: saving dropped N's middle name, prefix and suffix, every
// ADR after the first, the PO box and extended address, and extra URLs.
test('saving a contact keeps the vCard data the editor does not show', () => {
  const card = ical.components(ical.parse([
    'BEGIN:VCARD', 'VERSION:3.0', 'UID:c1', 'FN:Dr. Ada M. Byte Jr.',
    'N:Byte;Ada;Maria,Grace;Dr.;Jr.',
    'ADR;TYPE=HOME:PO Box 12;Apt 4;1 Main St;Springfield;IL;62701;USA',
    'ADR;TYPE=WORK:;;2 Office Rd;Shelbyville;IL;62565;USA',
    'URL:https://ada.example', 'URL;TYPE=WORK:https://work.example',
    'X-SOCIALPROFILE;TYPE="a;b":https://social.example/ada',
    'END:VCARD', '',
  ].join('\r\n')), 'VCARD')[0];
  const out = ical.buildVCard(contactFromCard(card));
  assert.match(out, /\r\nN:Byte;Ada;Maria,Grace;Dr\.;Jr\.\r\n/);
  assert.match(out, /\r\nADR;TYPE=HOME:PO Box 12;Apt 4;1 Main St;Springfield;IL;62701;USA\r\n/);
  assert.match(out, /\r\nADR;TYPE=WORK:;;2 Office Rd;Shelbyville;IL;62565;USA\r\n/);
  assert.match(out, /\r\nURL:https:\/\/ada\.example\r\n/);
  assert.match(out, /\r\nURL;TYPE=WORK:https:\/\/work\.example\r\n/);
  assert.match(out, /\r\nX-SOCIALPROFILE;TYPE="a;b":https:\/\/social\.example\/ada\r\n/);
  assert.equal(out.match(/\r\nADR/g).length, 2);
  assert.equal(out.match(/\r\nURL/g).length, 2);
});
