# Shared source-review qualification

This disposable change verifies review routing for mosaicos-repos/mosaic-sandbox-go.
The current shared policy selects Reflection Beam and Gemini through their APIs.
Every selected model must produce valid, complete output; model errors fail closed.
Existing CI and review-conversation requirements remain independently enforced.
Provider keys and the publisher signing key stay in protected Sandbox main.
This branch changes no product behavior or production configuration.
