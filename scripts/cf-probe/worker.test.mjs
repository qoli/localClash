import test from "node:test";
import assert from "node:assert/strict";
import worker from "./worker.mjs";

const nonce = "0123456789abcdef".repeat(2);
const path = "/v1/probe?nonce=" + nonce;
function probe(path, method = "GET") {
  const req = new Request("https://example.org" + path, { method });
  req.cf = { colo: "HKG", httpProtocol: "HTTP/2", city: "private" };
  return worker.fetch(req);
}

test("echo only a valid nonce and transport metadata", async () => {
  const res = probe(path);
  assert.equal(res.status, 200);
  assert.match(res.headers.get("cache-control"), /no-store/);
  assert.deepEqual(await res.json(), {
    probe: "localclash-cf-v1", nonce, colo: "HKG", protocol: "HTTP/2",
  });
});
test("reject invalid input and unrelated routes", () => {
  assert.equal(probe("/").status, 404);
  assert.equal(probe(path, "POST").status, 405);
  for (const value of ["/v1/probe", "/v1/probe?nonce=bad", path + "&nonce=" + nonce]) {
    assert.equal(probe(value).status, 400);
  }
});
