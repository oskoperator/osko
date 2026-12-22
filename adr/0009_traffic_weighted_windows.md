# ADR-0009: Traffic-weighted windows

## Status

accepted; supersedes the long-window derivation used since [ADR-0007](0007_slo_calculation_fixes.md)

## Context

Windows above 6h were computed as `avg_over_time(osko_sli_measurement{window="5m"}[28d])`, an average of ratios:

- It ignored traffic. One quiet hour at 50% errors followed by 23 busy clean hours gave a 24h burn rate of 21 instead of 0.22.
- One idle period recorded `0/0 = NaN`, which made every longer window NaN until it had passed, 28 days for the reporting window. Alerts on those windows could not fire.
- A good or bad series that did not exist yet removed the SLI altogether, so a total outage could go unnoticed.

Windows up to 6h read the raw series, 1155 minutes of raw samples per source series on every evaluation.

## Decision

1. Record `osko_sli_good_rate` and `osko_sli_total_rate` at the base window, and compute every longer window as `avg_over_time(good) / avg_over_time(total)`.
2. A missing good or bad series counts as zero while the total has data (`or total * 0`).
3. A window without traffic records no measurement instead of NaN.
4. Windows above 6h are evaluated every 4m in `<slo>_recording_long`, from rollups at the same resolution. 4m stays below the 5m PromQL lookback, so rules reading these series see no gaps.

## Consequences

- Raw samples read per evaluation drop by about 99%, and recorded samples read per minute by about 9x.
- Each SLO needs one more rule group, which counts against `ruler_max_rule_groups_per_tenant`.
- The new rates have no history before the upgrade. Each window covers only the time since the upgrade until it has filled, so the 28d SLI is complete after 28 days. `osko.dev/longWindowStrategy: raw` avoids this at a much higher query cost.
- A mistyped good query now reads as a total outage instead of an SLO without data.
- Burn-rate thresholds are still the SRE Workbook's values for a 30-day window, whatever the reporting window is.
