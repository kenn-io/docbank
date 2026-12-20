export const problem = (status: number, detail: string, code = "") =>
  new Response(JSON.stringify({ detail, code }), { status });
