# Legacy glob matcher

This is the matching engine from [gobwas/glob v0.2.3](https://github.com/gobwas/glob/tree/v0.2.3).
It is distributed under the MIT license in [LICENSE](LICENSE). Imports between the copied
packages use a private path so the Collector can select its own version of gobwas/glob.

The tagger uses this version to preserve the tags emitted by existing metadata mappings.
Changes to the matching engine should preserve the cases in `TestMetadataAsTags`.
