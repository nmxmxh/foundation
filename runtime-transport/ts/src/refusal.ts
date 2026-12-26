import { isJsonRecord } from "./jsonRecord";

/**
 * The server read the command and refused it. Another transport gets the same answer, so the
 * command bus does not send it again. `code` is the server's stable error code.
 */
export class CommandRefusedError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(message: string, status: number, code: string) {
    super(message);
    this.name = "CommandRefusedError";
    this.status = status;
    this.code = code;
  }
}

// Only a verdict on the request itself is final. A sign-in, a missing handler, a limit, or a
// server fault can differ on the next transport.
const finalStatuses = new Set([400, 409, 422]);

/** Reads a refusal from the server's error body, or gives undefined when another transport can still help. */
export const refusalFrom = (body: unknown, httpStatus?: number): CommandRefusedError | undefined => {
  const error = isJsonRecord(body) ? body.error : undefined;
  if (!isJsonRecord(error) || typeof error.message !== "string" || error.message.trim() === "") {
    return undefined;
  }
  const status = typeof error.status === "number" ? error.status : httpStatus;
  if (status === undefined || !finalStatuses.has(status)) {
    return undefined;
  }
  return new CommandRefusedError(error.message, status, typeof error.code === "string" ? error.code : "");
};
