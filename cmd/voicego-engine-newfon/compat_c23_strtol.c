//go:build linux && newfon_real && cgo

// The pinned libnewfon_tts.a contains an LMDB object compiled with glibc
// >= 2.38 headers, where strtol() is redirected to __isoc23_strtol. The
// catalog builder image is Debian 11 (glibc 2.31), which exports neither the
// symbol nor the C23 "0b"/"0B" binary prefix handling, so linking the archive
// there fails with "undefined reference to __isoc23_strtol". Provide a hidden
// C23-compatible implementation so the plugin links and runs on glibc >= 2.31.

#include <errno.h>
#include <limits.h>

static int newfon_c23_digit(unsigned char c) {
	if (c >= '0' && c <= '9') {
		return (int)(c - '0');
	}
	if (c >= 'a' && c <= 'z') {
		return (int)(c - 'a' + 10);
	}
	if (c >= 'A' && c <= 'Z') {
		return (int)(c - 'A' + 10);
	}
	return -1;
}

static int newfon_c23_space(unsigned char c) {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r';
}

__attribute__((visibility("hidden")))
long __isoc23_strtol(const char *nptr, char **endptr, int base) {
	const char *start = nptr;
	if (nptr == 0) {
		if (endptr != 0) {
			*endptr = 0;
		}
		return 0;
	}
	if (base != 0 && (base < 2 || base > 36)) {
		errno = EINVAL;
		if (endptr != 0) {
			*endptr = (char *)nptr;
		}
		return 0;
	}
	while (newfon_c23_space((unsigned char)*nptr)) {
		nptr++;
	}
	int negative = 0;
	if (*nptr == '+' || *nptr == '-') {
		negative = (*nptr == '-');
		nptr++;
	}
	if (base == 0 || base == 16) {
		if (nptr[0] == '0' && (nptr[1] == 'x' || nptr[1] == 'X')) {
			int digit = newfon_c23_digit((unsigned char)nptr[2]);
			if (digit >= 0 && digit < 16) {
				base = 16;
				nptr += 2;
			}
		}
	}
	if (base == 0 || base == 2) {
		if (nptr[0] == '0' && (nptr[1] == 'b' || nptr[1] == 'B')) {
			int digit = newfon_c23_digit((unsigned char)nptr[2]);
			if (digit == 0 || digit == 1) {
				base = 2;
				nptr += 2;
			}
		}
	}
	if (base == 0) {
		if (nptr[0] == '0') {
			base = 8;
		} else {
			base = 10;
		}
	}

	const char *digits = nptr;
	unsigned long acc = 0;
	unsigned long limit = negative ? ((unsigned long)LONG_MAX + 1UL) : (unsigned long)LONG_MAX;
	int overflow = 0;
	for (;;) {
		int digit = newfon_c23_digit((unsigned char)*nptr);
		if (digit < 0 || digit >= base) {
			break;
		}
		if (!overflow) {
			if (acc > (limit - (unsigned long)digit) / (unsigned long)base) {
				overflow = 1;
			} else {
				acc = acc * (unsigned long)base + (unsigned long)digit;
			}
		}
		nptr++;
	}
	if (nptr == digits) {
		if (endptr != 0) {
			*endptr = (char *)start;
		}
		return 0;
	}
	if (endptr != 0) {
		*endptr = (char *)nptr;
	}
	if (overflow) {
		errno = ERANGE;
		return negative ? LONG_MIN : LONG_MAX;
	}
	if (negative) {
		if (acc == (unsigned long)LONG_MAX + 1UL) {
			return LONG_MIN;
		}
		return -(long)acc;
	}
	return (long)acc;
}
