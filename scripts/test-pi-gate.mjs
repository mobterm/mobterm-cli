// The official Pi loader supplies the installed extension's real tool_call handler.
// An unbound call distinguishes policy states without a terminal or model credentials.
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { writeFile } from 'node:fs/promises';
import { join } from 'node:path';

export async function testInstalledPiGate(handler) {
  const store = process.env.MOBTERM_CONFIG_DIR;
  const write = (name, data) => writeFile(join(store,name), typeof data === 'string' ? data : JSON.stringify(data), {mode:0o600});
  const check = async (expected, label) => {
    const result = await handler({toolName:'bash', toolCallId:'', input:{command:'fixture'}},
      {mode:'tui', sessionManager:{getSessionId:()=>'pi-fixture'}});
    assert.equal(result?.reason, expected, label);
    if (expected) assert.equal(result.block, true, label);
    else assert.equal(result, undefined, label);
  };
  const enabled = 'MobTerm cannot bind this tool request';
  const unreadable = 'MobTerm cannot verify this tool approval';
  const installation = 'installation_pi_fixture';
  const pairID = 'canonical_pi_fixture', otherID = 'legacy_pi_fixture';
  const pair = {v:1,api_url:'https://example.invalid',installation_id:installation,pair_id:pairID,
    send_token:'fixture',encryption_key:'fixture',status:'active'};
  const binding = createHash('sha256').update([pair.api_url,installation,pairID,pair.send_token,pair.encryption_key].join('\0')).digest('hex');
  const row = {binding,operation_id:'operation_pi_fixture',expected_revision:0,revision:1,policy_generation:3,
    enabled:true,pi_gate:true,token:'activation_pi_fixture'};
  await write('installation.json',{v:1,installation_id:installation});
  await write('pairs.json',{[pairID]:pair});
  await check(undefined, 'default gate');
  await write('remote-access-v1.json',{[pairID]:row});
  await check(enabled, 'canonical separate consent enables the installed handler');
  await write('interaction-policy-v1.json','{');
  await check(enabled, 'canonical grant survives damaged obsolete policy');
  await write('remote-access-v1.json',{[pairID]:{...row,pi_gate:false}});
  await check(undefined, 'standard access alone with obsolete damaged policy');
  await write('interaction-policy-v1.json',{[pairID]:{pi:{approval:3}}});
  await check(undefined, 'stale same-Pair legacy grant');
  await write('pairs.json',{[pairID]:pair,[otherID]:{...pair,pair_id:otherID}});
  await write('interaction-policy-v1.json',{[otherID]:{pi:{approval:1}}});
  await check(enabled, 'other legacy Pair still participates');
  await write('interaction-policy-v1.json','{');
  await check(unreadable, 'undecidable live legacy Pair');
  await write('remote-access-v1.json',{[pairID]:row});
  await check(enabled, 'verified migrated grant alongside unreadable live legacy');
  await write('interaction-policy-v1.json',{[otherID]:{pi:{approval:1}}});
  await write('remote-access-v1.json','{');
  await check(unreadable, 'canonical damage cannot fall back to legacy');
  await write('interaction-policy-v1.json',{[pairID]:{pi:{approval:3}}});
  await write('remote-access-v1.json',{[pairID]:{...row,enabled:false,pi_gate:false,token:''}});
  await check(undefined, 'revoked migrated Pair suppresses its stale grant');
  console.log('PASS installed Pi tool_call canonical, legacy, opt-in, corruption and revocation');
}
