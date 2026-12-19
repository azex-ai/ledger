import { ApiRequestError } from "../client/client";

/*
 * Wallet client — the end-user consumption surface of the holder-scoped
 * wallet API (`/api/v1/holder/*`). A separate client from the admin
 * LedgerClient on purpose: different trust domain (holder token / host BFF
 * session, never an API key) and a read-only method set.
 *
 * Auth is callback-injected (docs/plans/2026-07-08-holder-scoped-wallet-surface.md §3.6):
 *  - Topology A (token): pass `getToken` — it is called for the first
 *    request and again ONCE on a 401 (expired token) before the request is
 *    retried; a second 401 surfaces as ApiRequestError.
 *  - Topology B (BFF): omit `getToken` — requests ride the host's own
 *    same-origin session (cookies), the BFF injects the holder.
 */

export interface WalletClientConfig {
  /** Base URL up to (not including) `/holder/*` — e.g. "/api/v1". */
  baseUrl: string;
  /**
   * Returns a holder token minted by the host backend. Called lazily for
   * the first request and once more per request after a 401. MUST be a
   * STABLE reference (module-level or `useCallback`'d) — WalletProvider
   * keys its client memo on it.
   */
  getToken?: () => Promise<string>;
  /**
   * Cache-identity of the CURRENT user (any stable per-user string — your
   * session user id). It is folded into every wallet query key, so a host
   * that reuses one QueryClient across account switches never serves one
   * holder's cached balances to another. Omit when the provider remounts
   * with a fresh QueryClient per session (the default provider behavior).
   */
  scope?: string;
  /** Optional fetch override (server use / tests). Stable reference, see above. */
  fetch?: typeof fetch;
}

// ---- Wire types (snake_case end-to-end, amounts as strings) ----

export interface WalletBalance {
  currency_uid: string;
  currency_code: string;
  available: string;
  pending: string;
  locked: string;
  /** = available + pending + locked */
  total: string;
}

export interface WalletTransaction {
  /** Journal uid — trace anchor, safe to display. */
  uid: string;
  /**
   * Small, deployment-stable vocabulary — the anchor for product-side label
   * overrides / i18n (see `TransactionList`'s `kindLabels` prop). Never the
   * ledger's internal journal-type code or uid.
   */
  kind: "deposit" | "withdrawal" | "transfer" | "fee" | "adjustment" | "other";
  /** Library-side default display label. */
  kind_label: string;
  direction: "in" | "out";
  /**
   * ALWAYS an absolute value (`postgres/holder_store.go`'s `net.Abs()`) —
   * `direction` carries the sign, never a leading "-" here. Consumers must
   * derive sign/color from `direction` via `formatSignedAmount` (fold it
   * into a signed string first, e.g. `direction === "out" ? "-"+amount :
   * amount`), never assume this string itself can be negative
   * (J-21, 2026-09-02 web audit).
   */
  amount: string;
  currency_uid: string;
  currency_code: string;
  occurred_at: string;
  /** Non-empty when this row reverses that journal (refund marker). */
  reversal_of_uid: string;
  memo: string;
  /**
   * The conversions this row's amount came from — an exchange's rate, or each
   * priced line of a metered charge ("10,000 INPUT_TOKEN at 0.002 = 20
   * CREDITS"). Always an array; empty when the row recorded none. Facts only:
   * the configuration version, rounding mode and unit exponents never reach
   * this surface. `TransactionList` renders these through `describeQuote`
   * and the `unitLabels` presenter map.
   */
  quotes: WalletTransactionQuote[];
  /**
   * True when the journal recorded quotes that are withheld from this holder:
   * it also carries other holders' entries, and a quote does not say whose
   * line it explains. `quotes` is then empty. `TransactionList` shows the
   * neutral `quotesOmittedLabel` ("Breakdown unavailable") instead of
   * implying no conversion happened.
   */
  quotes_omitted: boolean;
}

/** One applied conversion on a `WalletTransaction`. All numbers are decimal strings. */
export interface WalletTransactionQuote {
  /** Unit priced or sold — a currency code, or a measured unit with no wallet (e.g. `INPUT_TOKEN`). */
  source_code: string;
  /** How much of `source_code` went in. */
  source_quantity: string;
  /** `target_code` units per one `source_code` unit. */
  rate: string;
  target_code: string;
  /** What came out, at the target currency's precision. */
  target_amount: string;
}

export interface WalletHold {
  uid: string;
  amount: string;
  currency_uid: string;
  currency_code: string;
  created_at: string;
  expires_at: string;
}

export interface WalletDepositAddress {
  uid: string;
  /** EIP-55 checksummed EVM address. */
  address: string;
  created_at: string;
}

export interface WalletTransactionsPage {
  list: WalletTransaction[];
  next_cursor: string;
}

interface ErrorMessage {
  text: string;
  fields?: Record<string, string>;
}

type Envelope<T> =
  | { code: 200; message: null; data: T }
  | { code: number; message: ErrorMessage; data: null };

function qs(params: Record<string, string | number | undefined>): string {
  const entries = Object.entries(params).filter(
    ([, v]) => v !== undefined && v !== "",
  );
  if (entries.length === 0) return "";
  return (
    "?" +
    new URLSearchParams(entries.map(([k, v]) => [k, String(v)])).toString()
  );
}

export function createWalletClient(config: WalletClientConfig) {
  // Token cache holds the PROMISE, not the resolved value: the assignment in
  // refreshToken is synchronous, so N concurrent requests (WalletPanel
  // mounts balances + transactions + holds together) share ONE getToken()
  // call instead of minting N tokens. A rejected fetch clears the cache so
  // the next request retries instead of caching the failure forever.
  let tokenPromise: Promise<string> | null = null;

  function refreshToken(): Promise<string> {
    const p = config.getToken!().catch((err: unknown) => {
      if (tokenPromise === p) tokenPromise = null;
      throw err;
    });
    tokenPromise = p;
    return p;
  }

  async function request<T>(
    path: string,
    init?: RequestInit,
    retried = false,
  ): Promise<T> {
    const fetchImpl = config.fetch ?? globalThis.fetch;
    const headers: Record<string, string> = {
      "Content-Type": "application/json",
      ...(init?.headers as Record<string, string> | undefined),
    };
    let usedToken: Promise<string> | null = null;
    if (config.getToken) {
      usedToken = tokenPromise ?? refreshToken();
      headers["Authorization"] = `Bearer ${await usedToken}`;
    }
    const method = (init?.method ?? "GET").toUpperCase();
    if (
      !["GET", "HEAD", "OPTIONS"].includes(method) &&
      !headers["Idempotency-Key"]
    ) {
      headers["Idempotency-Key"] = crypto.randomUUID();
    }

    const res = await fetchImpl(`${config.baseUrl}${path}`, {
      ...init,
      headers,
      signal: init?.signal ?? AbortSignal.timeout(15_000),
    });

    if (res.status === 401 && config.getToken && !retried) {
      // Expired/rotated token: refresh once and retry; a second 401 falls
      // through to the error path below on the retried call. Concurrent
      // 401s dedupe too — only the first replaces the cached promise, the
      // rest see the already-refreshed one and just retry with it.
      if (tokenPromise === usedToken) {
        refreshToken();
      }
      // Carry the generated Idempotency-Key into the auth retry. The fresh
      // holder token overwrites Authorization below, while the logical write
      // keeps one idempotency identity across both HTTP attempts.
      return request<T>(path, { ...init, headers }, true);
    }

    const envelope = (await res.json().catch(() => null)) as Envelope<T> | null;
    if (!envelope || !res.ok || envelope.code !== 200) {
      const message =
        envelope?.message && typeof envelope.message === "object"
          ? envelope.message
          : { text: res.statusText || "Request failed" };
      throw new ApiRequestError(res.status, {
        code: envelope && envelope.code !== 200 ? envelope.code : 19999,
        message: message.text,
        fields: message.fields,
      });
    }
    return envelope.data as T;
  }

  return {
    /** Cache-identity for query keys (see WalletClientConfig.scope). */
    scope: config.scope ?? "",

    listBalances: (currencyUid?: string) =>
      request<{ list: WalletBalance[] }>(
        `/holder/balances${qs({ currency_uid: currencyUid })}`,
      ).then((d) => d.list),

    listTransactions: (params: { cursor?: string; limit?: number }) =>
      request<WalletTransactionsPage>(`/holder/transactions${qs(params)}`),

    // A currency's entire hold set can fall outside the newest page. Keep
    // the array contract and one timeout for the whole read.
    listHolds: async (): Promise<WalletHold[]> => {
      const holds: WalletHold[] = [];
      const seen = new Set<string>();
      const signal = AbortSignal.timeout(15_000);
      let cursor: string | undefined;
      for (;;) {
        const page: { list: WalletHold[]; next_cursor: string | null } =
          await request(`/holder/holds${qs({ cursor, limit: 100 })}`, { signal });
        holds.push(...page.list);
        if (!page.next_cursor) return holds;
        if (seen.has(page.next_cursor)) throw new Error("Repeated wallet holds cursor");
        cursor = page.next_cursor;
        seen.add(cursor);
      }
    },

    // 404s if the token-bound holder has none yet — use ensureDepositAddress
    // to issue one. The holder is never a request parameter, only the token.
    getDepositAddress: () =>
      request<WalletDepositAddress>("/holder/deposit-address"),

    // Idempotent: repeated calls for the same holder always return the same
    // address.
    ensureDepositAddress: () =>
      request<WalletDepositAddress>("/holder/deposit-address", {
        method: "POST",
      }),
  };
}

export type WalletClient = ReturnType<typeof createWalletClient>;
