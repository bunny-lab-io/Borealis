// Presentation only. The Engine and Agent still authorize and validate each operation.
export function isWindowsAgent(os) {
  return /\bwindows\b/i.test(String(os || ""));
}
