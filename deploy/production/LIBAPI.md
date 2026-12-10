# LIBAPI result storage

LIBAPI uses its own `S3_CENTER_TOKEN_LIB2API` token for the `assets` bucket and
the `lib2api/results/` prefix. It can upload and read its results; it cannot
delete objects or access another application's prefix. Configure this token
as `LIB_S3_CENTER_TOKEN` in lib2api's existing environment.

The `production-docker.yml` workflow's `provision_libapi_token` input applies
only this configuration through the hosted runner. It preserves the running
image, backs up configuration, checks health, and rolls back on failure. It
does not build on the server. Future normal releases retain this entry and
the existing server environment value.

The configuration was applied and checked by GitHub Actions run 48474191921.
The follow-up source synchronization intentionally skips a second application
deployment because the scoped token is already active with the verified image.
