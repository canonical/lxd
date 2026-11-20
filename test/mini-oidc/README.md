`mini-oidc` is an extremely basic OIDC provider which can be used with the `lxc` command line.
It doesn't use web authentication and instead just automatically approves any authentication request.

The user to authenticate as is read from a JSON file passed as the second argument, which is re-read on every request.
If the file is missing or has no `name`, device authorization is denied.
The file has the following format (all fields are optional):

```json
{
  "name": "test-user",
  "email": "test-user@example.com",
  "email_verified": true,
  "audience": ["extra-audience"]
}
```

`email_verified` is returned verbatim in the `email_verified` claim (so non-boolean values can be tested) and is omitted if unset.
`audience` is added to the audience of the issued access tokens, in addition to the client ID.

In the test suite, use the `set_oidc` and `update_oidc_user` helpers from `test/includes/oidc.sh` to write this file.
This effectively allows scripting a variety of users without having to deal with actual login.

The `storage` sub-package is a copy of https://github.com/zitadel/oidc/tree/main/example/server/storage with the exception of the added LXDDeviceClient, the `audience` argument of `CompleteDeviceAuthorization`, and `User.ExtraClaims`.
