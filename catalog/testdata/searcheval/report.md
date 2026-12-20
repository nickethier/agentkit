# Catalog search quality

Deterministic synthetic catalogs; see searcheval_test.go. Regenerate with `go test ./catalog/ -run TestSearchQualityReport -update`.

Lexical queries reuse tool vocabulary; paraphrase queries use synonyms the lexical index cannot match (informational).

| Tools | Style | Queries | Recall@1 | Recall@5 | Recall@20 | MRR@20 |
|---:|---|---:|---:|---:|---:|---:|
| 20 | lexical | 10 | 1.000 | 1.000 | 1.000 | 1.000 |
| 20 | paraphrase | 10 | 0.300 | 0.900 | 1.000 | 0.583 |
| 200 | lexical | 50 | 1.000 | 1.000 | 1.000 | 1.000 |
| 200 | paraphrase | 50 | 0.120 | 0.560 | 0.880 | 0.308 |
| 2000 | lexical | 50 | 1.000 | 1.000 | 1.000 | 1.000 |
| 2000 | paraphrase | 50 | 0.260 | 0.420 | 0.620 | 0.315 |
