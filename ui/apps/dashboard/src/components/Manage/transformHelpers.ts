const defaultCommentBlock = `// Rename this webhook to give the events a unique name,
    // or use a field from the incoming event as the event name.`;

//
// XXX: our server-side JS AST parser does not like ES6 style functions.
export const createTransform = ({
  eventName = `"webhook/request.received"`,
  dataParam = 'evt',
  commentBlock = defaultCommentBlock,
}): string => {
  return `// transform accepts the incoming JSON payload from your
// webhook and must return an object that is in the Inngest event format.
//
// The raw argument is the original stringified request body. This is useful
// when you want to perform HMAC validation within your Inngest functions.
function transform(evt, headers = {}, queryParams = {}, raw = "") {
  return {
    ${commentBlock}
    name: ${eventName},
    data: ${dataParam},
  };
};`;
};

export const defaultTransform = createTransform({});

export const defaultResponse = `// respond runs on GET and POST requests to your webhook URL (max 2 KB).
// Return { status, headers, body } to customize the HTTP response.
// Replace "YOUR_VERIFY_TOKEN" with your provider's verification token.
function respond(body, headers = {}, queryParams = {}, method = "POST") {
  if (method === "GET") {
    if (
      queryParams["hub.mode"]?.[0] === "subscribe" &&
      queryParams["hub.verify_token"]?.[0] === "YOUR_VERIFY_TOKEN"
    ) {
      return {
        status: 200,
        headers: { "Content-Type": "text/plain" },
        body: queryParams["hub.challenge"]?.[0] ?? "",
      };
    }
    return { status: 403, body: "Forbidden" };
  }

  return {
    status: 200,
    headers: { "Content-Type": "text/plain" },
    body: "OK",
  };
}`;

export function mergeIngestKeyMetadata(
  existing: Record<string, unknown> | null | undefined,
  key: 'transform' | 'response',
  value: string | undefined,
): Record<string, unknown> {
  const next: Record<string, unknown> = existing ? { ...existing } : {};
  if (value) {
    next[key] = value;
  } else {
    delete next[key];
  }
  return next;
}
