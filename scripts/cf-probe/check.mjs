import { randomBytes } from "node:crypto";

const nonce = randomBytes(16).toString("hex");
const control = process.argv[2] === "--control";
const url = new URL(control
  ? "https://cf-probe.ronniewong.cc/v1/probe"
  : "https://204443.xyz/v1/probe");

url.searchParams.set("nonce", nonce);
const start = performance.now();
const result = { host: url.hostname, outcome: "NETWORK_ERROR" };
try {
  const response = await fetch(url, {
    signal: AbortSignal.timeout(5000),
    redirect: "manual",
    headers: { Accept: "application/json" },
  });
  result.status = response.status;
  result.ray = response.headers.get("cf-ray");
  if (response.headers.get("cf-mitigated") === "challenge") {
    result.outcome = "CHALLENGED";
  } else if (response.status === 200 && response.headers.get("content-type")?.startsWith("application/json")) {
    const data = await response.json();
    if (data.probe === "localclash-cf-v1" && data.nonce === nonce) {
      result.outcome = "REACHED";
      result.colo = data.colo;
      result.protocol = data.protocol;
    } else {
      result.outcome = "INVALID_RESPONSE";
    }
  } else {
    result.outcome = "UNEXPECTED_RESPONSE";
  }
} catch (error) {
  if (error.name === "TimeoutError") result.outcome = "TIMEOUT";
  if (error.name === "SyntaxError") result.outcome = "INVALID_RESPONSE";
  result.error = error.cause?.code ?? error.name;
}
result.elapsedMs = Math.round(performance.now() - start);
console.log(JSON.stringify(result));
if (result.outcome !== "REACHED") process.exitCode = 1;
