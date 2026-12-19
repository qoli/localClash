// A challenge may replace the response before this handler runs.
// Only an exact nonce echo proves that the request reached this Worker.
export default {
  fetch(request) {
    const url = new URL(request.url);
    const headers = {
      "Cache-Control": "private, no-store, max-age=0",
      "X-Content-Type-Options": "nosniff",
      "Referrer-Policy": "no-referrer",
    };
    if (url.pathname !== "/v1/probe") {
      return Response.json({ error: "not_found" }, { status: 404, headers });
    }
    if (request.method !== "GET") {
      return Response.json({ error: "method_not_allowed" }, {
        status: 405, headers: { ...headers, Allow: "GET" },
      });
    }
    const values = url.searchParams.getAll("nonce");
    if (values.length !== 1 || !/^[a-f0-9]{32}$/.test(values[0])) {
      return Response.json({ error: "invalid_nonce" }, { status: 400, headers });
    }
    return Response.json({
      probe: "localclash-cf-v1",
      nonce: values[0],
      colo: request.cf?.colo ?? null,
      protocol: request.cf?.httpProtocol ?? null,
    }, { headers });
  },
};
