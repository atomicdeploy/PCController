import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

import {
  cppOutputPath,
  goOutputPath,
  renderCpp,
  renderGo,
  sourcePath,
  protectedBindings,
  syncProtocolContract,
  validateContract,
} from "./generate-protocol-contract.mjs";
import {validatePublishedBindings, renderBoardCpp, renderRust, renderDart} from "../../interfaces/controller-wire/registry.mjs";

async function loadContract() {
  return JSON.parse(await readFile(sourcePath, "utf8"));
}

test("generated protocol registry preserves the published native values", async () => {
  const contract = validateContract(await loadContract());
  const cpp = renderCpp(contract);
  const go = renderGo(contract);

  assert.match(cpp, /HostMenuDirectory = 0x42/);
  assert.match(cpp, /HostMenuContent = 0x43/);
  assert.match(cpp, /HostMenuStateGet = 0x44/);
  assert.match(cpp, /StatusLedChanged = 0x9E/);
  assert.match(cpp, /Unsafe = 0x06/);
  assert.match(go, /OpHostMenuDirectory\s+byte = 0x42/);
  assert.match(go, /OpHostMenuContent\s+byte = 0x43/);
  assert.match(go, /OpHostMenuStateGet\s+byte = 0x44/);
  assert.match(go, /ErrorUnsafe\s+byte = 6/);
});

test("checked-in protocol views are exactly reproducible", async () => {
  const contract = await loadContract();
  const [cpp, go] = await Promise.all([
    readFile(cppOutputPath, "utf8"),
    readFile(goOutputPath, "utf8"),
  ]);
  assert.equal(cpp, renderCpp(contract));
  assert.equal(go, renderGo(contract));
  await syncProtocolContract({ check: true });
});

test("registry validation rejects extension or error-number drift", async () => {
  const contract = await loadContract();
  const wrongExtension = structuredClone(contract);
  wrongExtension.opcodes.find((entry) => entry.cpp === "HostMenuContent").value = 0x46;
  assert.throws(() => validateContract(wrongExtension), /strictly ordered by value/);

  const wrongError = structuredClone(contract);
  wrongError.errors.find((entry) => entry.cpp === "Unsafe").value = 7;
  assert.throws(() => validateContract(wrongError), /Unsafe must remain 6/);
});

test("every published opcode and error is append-only in each explicit namespace", async () => {
  const source = await loadContract();
  const published = JSON.parse(await readFile(new URL("../../interfaces/controller-wire/published.json", import.meta.url), "utf8"));
  validatePublishedBindings(source, published);
  for (const namespace of ["controller", "board"]) {
    for (const kind of ["opcodes", "errors"]) {
      for (const entry of published[namespace][kind]) {
        const changed = structuredClone(source);
        const registry = namespace === "controller" ? changed : changed.board;
        registry[kind].find(row => row.cpp === entry.cpp).value = 0xFC;
        registry[kind].sort((a,b) => a.value-b.value);
        assert.throws(() => validatePublishedBindings(changed, published), undefined, namespace + "/" + entry.cpp);
        const removed = structuredClone(source);
        const target = namespace === "controller" ? removed : removed.board;
        target[kind] = target[kind].filter(row => row.cpp !== entry.cpp);
        assert.throws(() => validatePublishedBindings(removed, published));
      }
    }
  }
  const extended = structuredClone(source);
  extended.board.opcodes.push({cpp:"kOptionalProbe",go:"BoardOptionalProbe",rust:"OPTIONAL_PROBE",dart:"optionalProbe",value:0xFC,wireName:"OPTIONAL_PROBE"});
  validatePublishedBindings(extended, published); // Optional additions do not select a generation.
});

test("all consumer views preserve the audio/PWM namespace boundary", async () => {
  const contract = await loadContract();
  assert.equal(contract.opcodes.find(row => row.cpp === "PwmSet").value, 0x11);
  assert.equal(contract.board.opcodes.find(row => row.cpp === "kAudioCue").value, 0x11);
  assert.notEqual(contract.envelope.reserved, contract.board.envelope.reserved);
  assert.match(renderBoardCpp(contract), /kAudioCue = 0x11/);
  assert.match(renderRust(contract), /pub mod board[\s\S]*AUDIO_CUE: u8 = 0x11/);
  assert.match(renderRust(contract), /pub mod controller[\s\S]*PWM_SET: u8 = 0x11/);
  assert.match(renderDart(contract), /class BoardOpcode[\s\S]*audioCue = 0x11/);
});

test("renaming the board namespace cannot hide a change to protected wire values", async () => {
  const contract = await loadContract();
  const base = structuredClone(contract);
  base.previous = base.board;
  delete base.board;
  for (const row of [...base.previous.opcodes, ...base.previous.errors]) {
    row.go = row.go.replace(/^Board/, "Previous");
  }
  validatePublishedBindings(contract, protectedBindings(base));
  base.previous.opcodes[0].value++;
  assert.throws(() => validatePublishedBindings(contract, protectedBindings(base)), /published binding/);
  delete base.previous;
  assert.throws(() => protectedBindings(base), /one board registry/);
});
