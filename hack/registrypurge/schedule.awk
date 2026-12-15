# Checks a five-field cron schedule the way the registry's task timer reads it (UTC):
# minute 0-59, hour 0-23, day of month 1-31, month 1-12, day of week 0-6 (Sunday 0).
# Each field is a comma-separated list of *, n or n-m, each but n optionally /step.
# Exits 1 on anything else, so registry-purge-apply refuses a schedule before it
# changes the task. make has already admitted only digits, * / - , and spaces.
function item_ok(item, lo, hi,    parts, n, r, ends) {
	n = split(item, parts, "/")
	if (n > 2) return 0
	if (n == 2 && (parts[2] !~ /^[0-9]+$/ || parts[2] + 0 < 1 || parts[2] + 0 > hi)) return 0
	r = parts[1]
	if (r == "*") return 1
	if (r ~ /^[0-9]+$/) return n == 1 && r + 0 >= lo && r + 0 <= hi
	if (r ~ /^[0-9]+-[0-9]+$/) {
		split(r, ends, "-")
		return ends[1] + 0 >= lo && ends[2] + 0 <= hi && ends[1] + 0 <= ends[2] + 0
	}
	return 0
}
{
	lines++
	if (NF != 5) exit 1
	split("0 0 1 1 0", lo, " ")
	split("59 23 31 12 6", hi, " ")
	for (f = 1; f <= 5; f++) {
		n = split($f, items, ",")
		for (i = 1; i <= n; i++) if (!item_ok(items[i], lo[f], hi[f])) exit 1
	}
}
END { if (lines != 1) exit 1 }
