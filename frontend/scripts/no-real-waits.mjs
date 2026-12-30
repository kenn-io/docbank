// Tests must not wait on the real clock. See docs/internal/development.md#timing-checks.
const message = "Tests must not wait on the real clock. ";
const globals = new Set(["window", "globalThis", "self"]);

const rule = {
  create(context) {
    const report = (node, advice) => context.report({ node, message: message + advice });
    const name = (node) => (node?.type === "Identifier" ? node.name : undefined);
    return {
      ImportDeclaration(node) {
        if (/^(node:)?timers\/promises$/.test(node.source.value))
          report(node, "Wait for the state instead.");
      },
      CallExpression(node) {
        const { callee } = node;
        const member = callee.type === "MemberExpression" ? name(callee.property) : undefined;
        if (member === "waitForTimeout")
          return report(node, "Wait for the state with expect or expect.poll.");
        if (
          member === "waitForLoadState" &&
          node.arguments[0]?.type === "Literal" &&
          node.arguments[0].value === "networkidle"
        )
          return report(node, "networkidle waits for a quiet half second. Wait for the state.");
        const timer =
          name(callee) === "setTimeout" ||
          (member === "setTimeout" && globals.has(name(callee.object)));
        const delay = node.arguments[1];
        // A zero delay only lets queued work run.
        if (timer && delay && !(delay.type === "Literal" && delay.value === 0))
          report(node, "Use fakeDelay from src/test-settle.ts on a fake clock.");
      },
    };
  },
};

export default { meta: { name: "docbank" }, rules: { "no-real-waits": rule } };
