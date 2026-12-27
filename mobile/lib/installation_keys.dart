// Existing installations use their original private key names. Product
// names on the wire and in the UI never select a credential store.
const storagePrefix = String.fromEnvironment(
  'BOARD_STORAGE_PREFIX',
  defaultValue: 'board',
);
const storageProduct = String.fromEnvironment(
  'BOARD_STORAGE_PRODUCT',
  defaultValue: 'boardcontroller',
);
