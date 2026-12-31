const test = require('node:test');
const assert = require('node:assert');
const grpc = require('@grpc/grpc-js');

const charge = require('./charge');

const nextYear = new Date().getFullYear() + 1;

function request (cardNumber, year = nextYear) {
  return {
    amount: { currency_code: 'USD', units: 10, nanos: 0 },
    credit_card: {
      credit_card_number: cardNumber,
      credit_card_cvv: 123,
      credit_card_expiration_year: year,
      credit_card_expiration_month: 1
    }
  };
}

test('accepts a valid VISA card', () => {
  assert.ok(charge(request('4432801561520454')).transaction_id);
});

// Rejected cards are a problem with the request, not an outage.
for (const [name, req] of [
  ['invalid number', request('4432801561520455')],
  ['unaccepted card type (visa_electron)', request('4026000000000002')],
  ['expired card', request('4432801561520454', 2020)]
]) {
  test(`rejects ${name} with INVALID_ARGUMENT`, () => {
    assert.throws(() => charge(req), { code: grpc.status.INVALID_ARGUMENT });
  });
}

// checkoutservice asks for an earlier payment without a card. If there is none,
// it must be told so instead of being charged or getting an outage.
test('rejects an empty card with INVALID_ARGUMENT', () => {
  const empty = { credit_card_number: '', credit_card_cvv: 0, credit_card_expiration_year: 0, credit_card_expiration_month: 0 };
  assert.throws(
    () => charge({ ...request('4432801561520454'), credit_card: empty }),
    { code: grpc.status.INVALID_ARGUMENT }
  );
});
