import * as generated from "./generated/docbank.js";
import { APIError } from "./api-transport.js";
import { errorText } from "./settingsOptions.js";

/** One restart of Docbank and what it reports. The App owns it, so every view that offers the restart shows the same progress. */
export class DocbankRestart {
  restarting = $state(false);
  started = $state(false);
  timedOut = $state(false);
  openedWindow = $state(true);
  // Set when the server only restarts for the computer running Docbank.
  hint = $state("");
  error = $state("");
  // Counts replies saying no restart was pending, so each view reloads what it showed.
  notRequired = $state(0);
  private timer: ReturnType<typeof setTimeout> | undefined;

  constructor(
    /** A host app that embeds Docbank brings its view back after a restart, so no window opens. */
    readonly embedded: boolean,
    private readonly session: () => string,
    private readonly onauthfailure: (cause: unknown) => void,
  ) {}

  get underway(): boolean {
    return this.restarting || (this.started && !this.timedOut);
  }

  async restart(): Promise<void> {
    clearTimeout(this.timer);
    this.started = false;
    this.timedOut = false;
    this.restarting = true;
    this.error = "";
    this.hint = "";
    try {
      const reply = await generated.restartForSettings(
        { open_window: !this.embedded },
        { session: this.session() },
      );
      this.openedWindow = reply.open_window;
      this.started = true;
      this.timer = setTimeout(() => (this.timedOut = true), 15_000);
    } catch (cause) {
      if (cause instanceof APIError && cause.status === 401) this.onauthfailure(cause);
      else if (cause instanceof APIError && cause.code === "restart_not_required") {
        // The server has nothing to restart, so each view reloads.
        this.notRequired++;
      } else if (cause instanceof APIError && cause.code === "loopback_only")
        this.hint = errorText(cause);
      else this.error = errorText(cause);
    } finally {
      this.restarting = false;
    }
  }
}
