import { describe, expect, it } from "vitest";
import { compact, money, ms, num, pct, roundMoney } from "./format";
import { toMicros } from "./components/hooks";

// Built with the same locale as the code under test, so the tests pass on machines with another number format.
const local = (n: number, digits: number) =>
  n.toLocaleString(undefined, { minimumFractionDigits: digits, maximumFractionDigits: digits });

describe("money", () => {
  it("shows two decimals from one unit up", () => {
    expect(money(1_000_000)).toBe(`$${local(1, 2)}`);
    expect(money(1_234_567_890)).toBe(`$${local(1234.57, 2)}`);
  });

  it("keeps a tiny request cost visible instead of rounding it to 0.00", () => {
    expect(money(42)).toBe(`$${local(0.000042, 6)}`);
    expect(money(-42)).toBe(`$${local(-0.000042, 6)}`);
  });

  it("shows zero without extra decimals", () => {
    expect(money(0)).toBe(`$${local(0, 2)}`);
  });
});

describe("roundMoney", () => {
  it("always has two decimals and does not round a tiny amount to zero", () => {
    expect(roundMoney(670_500)).toBe(`$${local(0.67, 2)}`);
    expect(roundMoney(1_234_567_890)).toBe(`$${local(1234.57, 2)}`);
    expect(roundMoney(42)).toBe("< $0.01");
    expect(roundMoney(0)).toBe(`$${local(0, 2)}`);
  });
});

describe("toMicros", () => {
  it("does not lose a micro-unit to floating point", () => {
    expect(8.2 * 1_000_000).not.toBe(8_200_000); // why it rounds
    expect(toMicros(8.2)).toBe(8_200_000);
    expect(toMicros(0.000001)).toBe(1);
  });

  it("treats an empty form field as zero", () => {
    expect(toMicros(null)).toBe(0);
    expect(toMicros(undefined)).toBe(0);
  });
});

describe("pct, ms, num and compact", () => {
  it("gives small non-zero ratios a second decimal", () => {
    expect(pct(0)).toBe("0.0%");
    expect(pct(0.0042)).toBe("0.42%");
    expect(pct(0.01)).toBe("1.0%");
    expect(pct(1)).toBe("100.0%");
  });

  it("switches from milliseconds to seconds at one second", () => {
    expect(ms(12.4)).toBe("12 ms");
    expect(ms(999)).toBe("999 ms");
    expect(ms(1000)).toBe("1.00 s");
  });

  it("groups and shortens large numbers", () => {
    expect(num(1234567)).toBe(local(1234567, 0));
    expect(compact(999)).toBe("999");
    expect(compact(1500)).not.toBe("1500");
  });
});
