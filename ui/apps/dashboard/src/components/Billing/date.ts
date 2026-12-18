// Stripe subscriptions renew at midnight UTC, so payment due dates are shown in
// UTC; in a local timezone behind UTC, January 1 00:00 UTC would read as
// December 31 of the prior year.
const utcLongDate = new Intl.DateTimeFormat('en-US', {
  month: 'long',
  day: 'numeric',
  year: 'numeric',
  timeZone: 'UTC',
});

export function formatPaymentDueDate(date: Date): string {
  return utcLongDate.format(date);
}
