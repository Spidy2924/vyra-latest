import { Show, type Component } from "solid-js";
import { canManage, currentRole, readOnlyReason } from "../shared";

// Shown once, at the top of the shell, for an account the relay will refuse
// writes from. Without it a viewer sees buttons that look normal, presses one,
// and gets a 403 from the API with nothing on screen explaining why.
const ReadOnlyNotice: Component = () => (
  <Show when={!canManage() && currentRole() === "viewer"}>
    <div
      class="flex items-center gap-2 px-4 py-1.5 text-xs border-b border-amber-900/50 bg-amber-950/40 text-amber-200"
      role="status"
    >
      <span class="font-medium">Read-only account.</span>
      <span class="text-amber-200/80">{readOnlyReason}</span>
    </div>
  </Show>
);

export default ReadOnlyNotice;
