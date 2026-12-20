// Unit tests for the contact editor model (web/shared/store/contacts.js): what
// a stored card keeps when it is saved back through buildVCard.

import test from 'node:test';
import assert from 'node:assert/strict';
import * as ical from '../web/shared/ical.js';
import { contactFromCard, editedAdr } from '../web/shared/store/contacts.js';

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

// A comma-separated parameter is a list and stays bare; quoting it turned
// TYPE=HOME,PREF into one unknown type.
test('a preserved line keeps a parameter list unquoted', () => {
  const card = ical.components(ical.parse([
    'BEGIN:VCARD', 'VERSION:3.0', 'UID:c2', 'FN:Ada', 'N:Byte;Ada;;;',
    'ADR;TYPE=HOME:;;1 Main St;Springfield;;;', 'ADR;TYPE=WORK,PREF:;;2 Office Rd;Shelbyville;;;',
    'IMPP;TYPE=HOME,PREF:xmpp:ada@example.org', 'END:VCARD', '',
  ].join('\r\n')), 'VCARD')[0];
  const out = ical.buildVCard(contactFromCard(card));
  assert.match(out, /\r\nADR;TYPE=WORK,PREF:;;2 Office Rd;Shelbyville;;;\r\n/);
  assert.match(out, /\r\nIMPP;TYPE=HOME,PREF:xmpp:ada@example\.org\r\n/);
});

test('emptying every shown address field removes the address', () => {
  const stored = { type: 'HOME', pobox: 'PO Box 12', ext: 'Apt 4', street: '1 Main St', city: 'X', region: '', postal: '', country: '' };
  const none = { street: '', city: '', region: '', postal: '', country: '' };
  const out = ical.buildVCard({ uid: 'c3', fn: 'Ada', adr: editedAdr(stored, none) });
  assert.doesNotMatch(out, /\r\nADR/);
  const kept = editedAdr(stored, { ...none, street: '2 Main St' });
  assert.equal(kept.pobox, 'PO Box 12');
  assert.equal(kept.street, '2 Main St');
});
