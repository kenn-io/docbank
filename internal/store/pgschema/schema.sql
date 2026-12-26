-- Native document search projections retain canonical source bytes separately.
-- Normalize only the search projection; retained names and evidence stay exact.
-- Splitting punctuation keeps file extensions from becoming whole host tokens.
-- Pasted from go.kenn.io/kit/search/postgres.FoldBody("value"); change only through a new migration.
CREATE FUNCTION {{schema}}.match_text(value TEXT) RETURNS TEXT
LANGUAGE SQL IMMUTABLE PARALLEL SAFE
RETURN CASE WHEN octet_length(value) = char_length(value) OR value COLLATE "und-x-icu" !~ E'[\u00b5\u00c0-\u00c5\u00c7-\u00cf\u00d1-\u00d6\u00d8-\u00dd\u00df-\u00e5\u00e7-\u00ef\u00f1-\u00f6\u00f8-\u00fd\u00ff-\u0125\u0128-\u0130\u0134-\u0137\u0139-\u013e\u0141-\u0149\u014c-\u0151\u0154-\u0165\u0168-\u017f\u01a0\u01a1\u01af\u01b0\u01cd-\u01dc\u01de-\u01e3\u01e6-\u01f0\u01f4\u01f5\u01f8-\u021b\u021e\u021f\u0226-\u0233\u0300-\u036f\u0374\u037e\u0386-\u038a\u038c\u038e-\u0390\u03a3\u03aa-\u03b0\u03c2\u03ca-\u03ce\u03d0\u03d1\u03d3-\u03d6\u03f0\u03f1\u03f5\u0401\u0451\u0483-\u0489\u0587\u0591-\u05bd\u05bf\u05c1\u05c2\u05c4\u05c5\u05c7\u0610-\u061a\u064b-\u065f\u0670\u06d6-\u06dc\u06df-\u06e4\u06e7\u06e8\u06ea-\u06ed\u0711\u0730-\u074a\u07a6-\u07b0\u07eb-\u07f3\u07fd\u0816-\u0819\u081b-\u0823\u0825-\u0827\u0829-\u082d\u0859-\u085b\u0897-\u089f\u08ca-\u08e1\u08e3-\u0903\u093a-\u093c\u093e-\u094f\u0951-\u095f\u0962\u0963\u0981-\u0983\u09bc\u09be-\u09c4\u09c7\u09c8\u09cb-\u09cd\u09d7\u09dc\u09dd\u09df\u09e2\u09e3\u09fe\u0a01-\u0a03\u0a33\u0a36\u0a3c\u0a3e-\u0a42\u0a47\u0a48\u0a4b-\u0a4d\u0a51\u0a59-\u0a5b\u0a5e\u0a70\u0a71\u0a75\u0a81-\u0a83\u0abc\u0abe-\u0ac5\u0ac7-\u0ac9\u0acb-\u0acd\u0ae2\u0ae3\u0afa-\u0aff\u0b01-\u0b03\u0b3c\u0b3e-\u0b44\u0b47\u0b48\u0b4b-\u0b4d\u0b55-\u0b57\u0b5c\u0b5d\u0b62\u0b63\u0b82\u0bbe-\u0bc2\u0bc6-\u0bc8\u0bca-\u0bcd\u0bd7\u0c00-\u0c04\u0c3c\u0c3e-\u0c44\u0c46-\u0c48\u0c4a-\u0c4d\u0c55\u0c56\u0c62\u0c63\u0c81-\u0c83\u0cbc\u0cbe-\u0cc4\u0cc6-\u0cc8\u0cca-\u0ccd\u0cd5\u0cd6\u0ce2\u0ce3\u0cf3\u0d00-\u0d03\u0d3b\u0d3c\u0d3e-\u0d44\u0d46-\u0d48\u0d4a-\u0d4d\u0d57\u0d62\u0d63\u0d81-\u0d83\u0dca\u0dcf-\u0dd4\u0dd6\u0dd8-\u0ddf\u0df2\u0df3\u0e31\u0e34-\u0e3a\u0e47-\u0e4e\u0eb1\u0eb4-\u0ebc\u0ec8-\u0ece\u0f18\u0f19\u0f35\u0f37\u0f39\u0f3e\u0f3f\u0f43\u0f4d\u0f52\u0f57\u0f5c\u0f69\u0f71-\u0f84\u0f86\u0f87\u0f8d-\u0f97\u0f99-\u0fbc\u0fc6\u102b-\u103e\u1056-\u1059\u105e-\u1060\u1062-\u1064\u1067-\u106d\u1071-\u1074\u1082-\u108d\u108f\u109a-\u109d\u1161-\u1175\u11a8-\u11c2\u135d-\u135f\u13a0-\u13f5\u13f8-\u13fd\u1712-\u1715\u1732-\u1734\u1752\u1753\u1772\u1773\u17b4-\u17d3\u17dd\u180b-\u180d\u180f\u1885\u1886\u18a9\u1920-\u192b\u1930-\u193b\u1a17-\u1a1b\u1a55-\u1a5e\u1a60-\u1a7c\u1a7f\u1ab0-\u1add\u1ae0-\u1aeb\u1b00-\u1b04\u1b34-\u1b44\u1b6b-\u1b73\u1b80-\u1b82\u1ba1-\u1bad\u1be6-\u1bf3\u1c24-\u1c37\u1c80-\u1c89\u1cd0-\u1cd2\u1cd4-\u1ce8\u1ced\u1cf4\u1cf7-\u1cf9\u1dc0-\u1e9b\u1e9e\u1ea0-\u1ef9\u1f00-\u1f15\u1f18-\u1f1d\u1f20-\u1f45\u1f48-\u1f4d\u1f50-\u1f57\u1f59\u1f5b\u1f5d\u1f5f-\u1f7d\u1f80-\u1fb4\u1fb6-\u1fbc\u1fbe\u1fc2-\u1fc4\u1fc6-\u1fcc\u1fd0-\u1fd3\u1fd6-\u1fdb\u1fe0-\u1fec\u1fee\u1fef\u1ff2-\u1ff4\u1ff6-\u1ffd\u2000\u2001\u20d0-\u20f0\u212b\u2329\u232a\u2adc\u2cef-\u2cf1\u2d7f\u2de0-\u2dff\u302a-\u302f\u3099\u309a\ua66f-\ua672\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1\ua7cb\ua7cc\ua7ce\ua7d2\ua7d4\ua7da\ua7dc\ua802\ua806\ua80b\ua823-\ua827\ua82c\ua880\ua881\ua8b4-\ua8c5\ua8e0-\ua8f1\ua8ff\ua926-\ua92d\ua947-\ua953\ua980-\ua983\ua9b3-\ua9c0\ua9e5\uaa29-\uaa36\uaa43\uaa4c\uaa4d\uaa7b-\uaa7d\uaab0\uaab2-\uaab4\uaab7\uaab8\uaabe\uaabf\uaac1\uaaeb-\uaaef\uaaf5\uaaf6\uab70-\uabbf\uabe3-\uabea\uabec\uabed\uf900-\ufa0d\ufa10\ufa12\ufa15-\ufa1e\ufa20\ufa22\ufa25\ufa26\ufa2a-\ufa6d\ufa70-\ufad9\ufb00-\ufb06\ufb13-\ufb17\ufb1d-\ufb1f\ufb2a-\ufb36\ufb38-\ufb3c\ufb3e\ufb40\ufb41\ufb43\ufb44\ufb46-\ufb4e\ufe00-\ufe0f\ufe20-\ufe2f\uff10-\uff19\uff21-\uff3a\uff41-\uff5a\U000101fd\U000102e0\U00010376-\U0001037a\U00010a01-\U00010a03\U00010a05\U00010a06\U00010a0c-\U00010a0f\U00010a38-\U00010a3a\U00010a3f\U00010ae5\U00010ae6\U00010d24-\U00010d27\U00010d50-\U00010d65\U00010d69-\U00010d6d\U00010eab\U00010eac\U00010efa-\U00010eff\U00010f46-\U00010f50\U00010f82-\U00010f85\U00011000-\U00011002\U00011038-\U00011046\U00011070\U00011073\U00011074\U0001107f-\U00011082\U000110b0-\U000110ba\U000110c2\U00011100-\U00011102\U00011127-\U00011134\U00011145\U00011146\U00011173\U00011180-\U00011182\U000111b3-\U000111c0\U000111c9-\U000111cc\U000111ce\U000111cf\U0001122c-\U00011237\U0001123e\U00011241\U000112df-\U000112ea\U00011300-\U00011303\U0001133b\U0001133c\U0001133e-\U00011344\U00011347\U00011348\U0001134b-\U0001134d\U00011357\U00011362\U00011363\U00011366-\U0001136c\U00011370-\U00011374\U000113b8-\U000113c0\U000113c2\U000113c5\U000113c7-\U000113ca\U000113cc-\U000113d0\U000113d2\U000113e1\U000113e2\U00011435-\U00011446\U0001145e\U000114b0-\U000114c3\U000115af-\U000115b5\U000115b8-\U000115c0\U000115dc\U000115dd\U00011630-\U00011640\U000116ab-\U000116b7\U0001171d-\U0001172b\U0001182c-\U0001183a\U00011930-\U00011935\U00011937\U00011938\U0001193b-\U0001193e\U00011940\U00011942\U00011943\U000119d1-\U000119d7\U000119da-\U000119e0\U000119e4\U00011a01-\U00011a0a\U00011a33-\U00011a39\U00011a3b-\U00011a3e\U00011a47\U00011a51-\U00011a5b\U00011a8a-\U00011a99\U00011b60-\U00011b67\U00011c2f-\U00011c36\U00011c38-\U00011c3f\U00011c92-\U00011ca7\U00011ca9-\U00011cb6\U00011d31-\U00011d36\U00011d3a\U00011d3c\U00011d3d\U00011d3f-\U00011d45\U00011d47\U00011d8a-\U00011d8e\U00011d90\U00011d91\U00011d93-\U00011d97\U00011ef3-\U00011ef6\U00011f00\U00011f01\U00011f03\U00011f34-\U00011f3a\U00011f3e-\U00011f42\U00011f5a\U00013440\U00013447-\U00013455\U0001611e-\U0001612f\U00016af0-\U00016af4\U00016b30-\U00016b36\U00016d67\U00016d68\U00016ea0-\U00016eb8\U00016f4f\U00016f51-\U00016f87\U00016f8f-\U00016f92\U00016fe4\U00016ff0\U00016ff1\U0001bc9d\U0001bc9e\U0001cf00-\U0001cf2d\U0001cf30-\U0001cf46\U0001d15e-\U0001d169\U0001d16d-\U0001d172\U0001d17b-\U0001d182\U0001d185-\U0001d18b\U0001d1aa-\U0001d1ad\U0001d1bb-\U0001d1c0\U0001d242-\U0001d244\U0001da00-\U0001da36\U0001da3b-\U0001da6c\U0001da75\U0001da84\U0001da9b-\U0001da9f\U0001daa1-\U0001daaf\U0001e000-\U0001e006\U0001e008-\U0001e018\U0001e01b-\U0001e021\U0001e023\U0001e024\U0001e026-\U0001e02a\U0001e08f\U0001e130-\U0001e136\U0001e2ae\U0001e2ec-\U0001e2ef\U0001e4ec-\U0001e4ef\U0001e5ee\U0001e5ef\U0001e6e3\U0001e6e6\U0001e6ee\U0001e6ef\U0001e6f5\U0001e8d0-\U0001e8d6\U0001e944-\U0001e94a\U0002f800-\U0002fa1d\U000e0100-\U000e01ef]' THEN lower(value COLLATE "und-x-icu") WHEN value COLLATE "und-x-icu" !~ E'[\u00b5\u00d8\u00df\u00f8\u0110\u0111\u0141\u0142\u0149\u017f\u01fe\u01ff\u0345\u03a3\u03c2\u03d0\u03d1\u03d5\u03d6\u03f0\u03f1\u03f5\u0587\u13a0-\u13f5\u13f8-\u13fd\u1c80-\u1c89\u1e9a\u1e9b\u1e9e\u1f80-\u1faf\u1fb2-\u1fb4\u1fb7\u1fbc\u1fc2-\u1fc4\u1fc7\u1fcc\u1ff2-\u1ff4\u1ff7\u1ffc\ua7cb\ua7cc\ua7ce\ua7d2\ua7d4\ua7da\ua7dc\uab70-\uabbf\ufb00-\ufb06\ufb13-\ufb17\uff10-\uff19\uff21-\uff3a\uff41-\uff5a\U00010d50-\U00010d65\U00016ea0-\U00016eb8]' THEN normalize(lower(reverse(regexp_replace(reverse(regexp_replace(normalize(value COLLATE "und-x-icu", NFD), E'([A-Za-z\u00aa\u00ba\u00c6\u00d0\u00d8\u00de\u00df\u00e6\u00f0\u00f8\u00fe\u0110\u0111\u0126\u0127\u0131-\u0133\u0138\u013f-\u0142\u0149-\u014b\u0152\u0153\u0166\u0167\u017f-\u019f\u01a2-\u01ae\u01b1-\u01cc\u01dd\u01e4\u01e5\u01f1-\u01f3\u01f6\u01f7\u021c\u021d\u0220-\u0225\u0234-\u02b8\u02e0-\u02e4\u0370-\u0373\u0376\u0377\u037a-\u037d\u037f\u0391-\u03a1\u03a3-\u03a9\u03b1-\u03c9\u03cf-\u03d2\u03d5-\u03e1\u03f0-\u03f5\u03f7-\u03ff\u1d00-\u1d2a\u1d2c-\u1d77\u1d79-\u1dbf\u1e9a\u1e9c-\u1e9f\u1efa-\u1eff\u2071\u207f\u2090-\u209c\u2132\u214e\u2183\u2184\u2c60-\u2c7f\ua722-\ua787\ua78b-\ua7dc\ua7f1-\ua7ff\uab30-\uab5a\uab5c-\uab69\ufb00-\ufb06\uff21-\uff3a\uff41-\uff5a\U00010780-\U00010785\U00010787-\U000107b0\U000107b2-\U000107ba\U0001df00-\U0001df1e\U0001df25-\U0001df2a])[\u0300-\u036f\u0483-\u0487\u0591-\u05bd\u05bf\u05c1\u05c2\u05c4\u05c5\u05c7\u0610-\u061a\u064b-\u065f\u0670\u06d6-\u06dc\u06df-\u06e4\u06e7\u06e8\u06ea-\u06ed\u0711\u0730-\u074a\u07a6-\u07b0\u07eb-\u07f3\u07fd\u0816-\u0819\u081b-\u0823\u0825-\u0827\u0829-\u082d\u0859-\u085b\u0897-\u089f\u08ca-\u08e1\u08e3-\u0902\u093a\u093c\u0941-\u0948\u094d\u0951-\u0957\u0962\u0963\u0981\u09bc\u09c1-\u09c4\u09cd\u09e2\u09e3\u09fe\u0a01\u0a02\u0a3c\u0a41\u0a42\u0a47\u0a48\u0a4b-\u0a4d\u0a51\u0a70\u0a71\u0a75\u0a81\u0a82\u0abc\u0ac1-\u0ac5\u0ac7\u0ac8\u0acd\u0ae2\u0ae3\u0afa-\u0aff\u0b01\u0b3c\u0b3f\u0b41-\u0b44\u0b4d\u0b55\u0b56\u0b62\u0b63\u0b82\u0bc0\u0bcd\u0c00\u0c04\u0c3c\u0c3e-\u0c40\u0c46-\u0c48\u0c4a-\u0c4d\u0c55\u0c56\u0c62\u0c63\u0c81\u0cbc\u0cbf\u0cc6\u0ccc\u0ccd\u0ce2\u0ce3\u0d00\u0d01\u0d3b\u0d3c\u0d41-\u0d44\u0d4d\u0d62\u0d63\u0d81\u0dca\u0dd2-\u0dd4\u0dd6\u0e31\u0e34-\u0e3a\u0e47-\u0e4e\u0eb1\u0eb4-\u0ebc\u0ec8-\u0ece\u0f18\u0f19\u0f35\u0f37\u0f39\u0f71-\u0f7e\u0f80-\u0f84\u0f86\u0f87\u0f8d-\u0f97\u0f99-\u0fbc\u0fc6\u102d-\u1030\u1032-\u1037\u1039\u103a\u103d\u103e\u1058\u1059\u105e-\u1060\u1071-\u1074\u1082\u1085\u1086\u108d\u109d\u135d-\u135f\u1712-\u1714\u1732\u1733\u1752\u1753\u1772\u1773\u17b4\u17b5\u17b7-\u17bd\u17c6\u17c9-\u17d3\u17dd\u180b-\u180d\u180f\u1885\u1886\u18a9\u1920-\u1922\u1927\u1928\u1932\u1939-\u193b\u1a17\u1a18\u1a1b\u1a56\u1a58-\u1a5e\u1a60\u1a62\u1a65-\u1a6c\u1a73-\u1a7c\u1a7f\u1ab0-\u1abd\u1abf-\u1add\u1ae0-\u1aeb\u1b00-\u1b03\u1b34\u1b36-\u1b3a\u1b3c\u1b42\u1b6b-\u1b73\u1b80\u1b81\u1ba2-\u1ba5\u1ba8\u1ba9\u1bab-\u1bad\u1be6\u1be8\u1be9\u1bed\u1bef-\u1bf1\u1c2c-\u1c33\u1c36\u1c37\u1cd0-\u1cd2\u1cd4-\u1ce0\u1ce2-\u1ce8\u1ced\u1cf4\u1cf8\u1cf9\u1dc0-\u1dff\u20d0-\u20dc\u20e1\u20e5-\u20f0\u2cef-\u2cf1\u2d7f\u2de0-\u2dff\u302a-\u302d\u3099\u309a\ua66f\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1\ua802\ua806\ua80b\ua825\ua826\ua82c\ua8c4\ua8c5\ua8e0-\ua8f1\ua8ff\ua926-\ua92d\ua947-\ua951\ua980-\ua982\ua9b3\ua9b6-\ua9b9\ua9bc\ua9bd\ua9e5\uaa29-\uaa2e\uaa31\uaa32\uaa35\uaa36\uaa43\uaa4c\uaa7c\uaab0\uaab2-\uaab4\uaab7\uaab8\uaabe\uaabf\uaac1\uaaec\uaaed\uaaf6\uabe5\uabe8\uabed\ufb1e\ufe00-\ufe0f\ufe20-\ufe2f\U000101fd\U000102e0\U00010376-\U0001037a\U00010a01-\U00010a03\U00010a05\U00010a06\U00010a0c-\U00010a0f\U00010a38-\U00010a3a\U00010a3f\U00010ae5\U00010ae6\U00010d24-\U00010d27\U00010d69-\U00010d6d\U00010eab\U00010eac\U00010efa-\U00010eff\U00010f46-\U00010f50\U00010f82-\U00010f85\U00011001\U00011038-\U00011046\U00011070\U00011073\U00011074\U0001107f-\U00011081\U000110b3-\U000110b6\U000110b9\U000110ba\U000110c2\U00011100-\U00011102\U00011127-\U0001112b\U0001112d-\U00011134\U00011173\U00011180\U00011181\U000111b6-\U000111be\U000111c9-\U000111cc\U000111cf\U0001122f-\U00011231\U00011234\U00011236\U00011237\U0001123e\U00011241\U000112df\U000112e3-\U000112ea\U00011300\U00011301\U0001133b\U0001133c\U00011340\U00011366-\U0001136c\U00011370-\U00011374\U000113bb-\U000113c0\U000113ce\U000113d0\U000113d2\U000113e1\U000113e2\U00011438-\U0001143f\U00011442-\U00011444\U00011446\U0001145e\U000114b3-\U000114b8\U000114ba\U000114bf\U000114c0\U000114c2\U000114c3\U000115b2-\U000115b5\U000115bc\U000115bd\U000115bf\U000115c0\U000115dc\U000115dd\U00011633-\U0001163a\U0001163d\U0001163f\U00011640\U000116ab\U000116ad\U000116b0-\U000116b5\U000116b7\U0001171d\U0001171f\U00011722-\U00011725\U00011727-\U0001172b\U0001182f-\U00011837\U00011839\U0001183a\U0001193b\U0001193c\U0001193e\U00011943\U000119d4-\U000119d7\U000119da\U000119db\U000119e0\U00011a01-\U00011a0a\U00011a33-\U00011a38\U00011a3b-\U00011a3e\U00011a47\U00011a51-\U00011a56\U00011a59-\U00011a5b\U00011a8a-\U00011a96\U00011a98\U00011a99\U00011b60\U00011b62-\U00011b64\U00011b66\U00011c30-\U00011c36\U00011c38-\U00011c3d\U00011c3f\U00011c92-\U00011ca7\U00011caa-\U00011cb0\U00011cb2\U00011cb3\U00011cb5\U00011cb6\U00011d31-\U00011d36\U00011d3a\U00011d3c\U00011d3d\U00011d3f-\U00011d45\U00011d47\U00011d90\U00011d91\U00011d95\U00011d97\U00011ef3\U00011ef4\U00011f00\U00011f01\U00011f36-\U00011f3a\U00011f40\U00011f42\U00011f5a\U00013440\U00013447-\U00013455\U0001611e-\U00016129\U0001612d-\U0001612f\U00016af0-\U00016af4\U00016b30-\U00016b36\U00016f4f\U00016f8f-\U00016f92\U00016fe4\U0001bc9d\U0001bc9e\U0001cf00-\U0001cf2d\U0001cf30-\U0001cf46\U0001d167-\U0001d169\U0001d17b-\U0001d182\U0001d185-\U0001d18b\U0001d1aa-\U0001d1ad\U0001d242-\U0001d244\U0001da00-\U0001da36\U0001da3b-\U0001da6c\U0001da75\U0001da84\U0001da9b-\U0001da9f\U0001daa1-\U0001daaf\U0001e000-\U0001e006\U0001e008-\U0001e018\U0001e01b-\U0001e021\U0001e023\U0001e024\U0001e026-\U0001e02a\U0001e08f\U0001e130-\U0001e136\U0001e2ae\U0001e2ec-\U0001e2ef\U0001e4ec-\U0001e4ef\U0001e5ee\U0001e5ef\U0001e6e3\U0001e6e6\U0001e6ee\U0001e6ef\U0001e6f5\U0001e8d0-\U0001e8d6\U0001e944-\U0001e94a\U000e0100-\U000e01ef]+', E'\x5c1', 'g')), E'\u0308(\x3f=[\u0300-\u036f\u0483-\u0487\u0591-\u05bd\u05bf\u05c1\u05c2\u05c4\u05c5\u05c7\u0610-\u061a\u064b-\u065f\u0670\u06d6-\u06dc\u06df-\u06e4\u06e7\u06e8\u06ea-\u06ed\u0711\u0730-\u074a\u07a6-\u07b0\u07eb-\u07f3\u07fd\u0816-\u0819\u081b-\u0823\u0825-\u0827\u0829-\u082d\u0859-\u085b\u0897-\u089f\u08ca-\u08e1\u08e3-\u0902\u093a\u093c\u0941-\u0948\u094d\u0951-\u0957\u0962\u0963\u0981\u09bc\u09c1-\u09c4\u09cd\u09e2\u09e3\u09fe\u0a01\u0a02\u0a3c\u0a41\u0a42\u0a47\u0a48\u0a4b-\u0a4d\u0a51\u0a70\u0a71\u0a75\u0a81\u0a82\u0abc\u0ac1-\u0ac5\u0ac7\u0ac8\u0acd\u0ae2\u0ae3\u0afa-\u0aff\u0b01\u0b3c\u0b3f\u0b41-\u0b44\u0b4d\u0b55\u0b56\u0b62\u0b63\u0b82\u0bc0\u0bcd\u0c00\u0c04\u0c3c\u0c3e-\u0c40\u0c46-\u0c48\u0c4a-\u0c4d\u0c55\u0c56\u0c62\u0c63\u0c81\u0cbc\u0cbf\u0cc6\u0ccc\u0ccd\u0ce2\u0ce3\u0d00\u0d01\u0d3b\u0d3c\u0d41-\u0d44\u0d4d\u0d62\u0d63\u0d81\u0dca\u0dd2-\u0dd4\u0dd6\u0e31\u0e34-\u0e3a\u0e47-\u0e4e\u0eb1\u0eb4-\u0ebc\u0ec8-\u0ece\u0f18\u0f19\u0f35\u0f37\u0f39\u0f71-\u0f7e\u0f80-\u0f84\u0f86\u0f87\u0f8d-\u0f97\u0f99-\u0fbc\u0fc6\u102d-\u1030\u1032-\u1037\u1039\u103a\u103d\u103e\u1058\u1059\u105e-\u1060\u1071-\u1074\u1082\u1085\u1086\u108d\u109d\u135d-\u135f\u1712-\u1714\u1732\u1733\u1752\u1753\u1772\u1773\u17b4\u17b5\u17b7-\u17bd\u17c6\u17c9-\u17d3\u17dd\u180b-\u180d\u180f\u1885\u1886\u18a9\u1920-\u1922\u1927\u1928\u1932\u1939-\u193b\u1a17\u1a18\u1a1b\u1a56\u1a58-\u1a5e\u1a60\u1a62\u1a65-\u1a6c\u1a73-\u1a7c\u1a7f\u1ab0-\u1abd\u1abf-\u1add\u1ae0-\u1aeb\u1b00-\u1b03\u1b34\u1b36-\u1b3a\u1b3c\u1b42\u1b6b-\u1b73\u1b80\u1b81\u1ba2-\u1ba5\u1ba8\u1ba9\u1bab-\u1bad\u1be6\u1be8\u1be9\u1bed\u1bef-\u1bf1\u1c2c-\u1c33\u1c36\u1c37\u1cd0-\u1cd2\u1cd4-\u1ce0\u1ce2-\u1ce8\u1ced\u1cf4\u1cf8\u1cf9\u1dc0-\u1dff\u20d0-\u20dc\u20e1\u20e5-\u20f0\u2cef-\u2cf1\u2d7f\u2de0-\u2dff\u302a-\u302d\u3099\u309a\ua66f\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1\ua802\ua806\ua80b\ua825\ua826\ua82c\ua8c4\ua8c5\ua8e0-\ua8f1\ua8ff\ua926-\ua92d\ua947-\ua951\ua980-\ua982\ua9b3\ua9b6-\ua9b9\ua9bc\ua9bd\ua9e5\uaa29-\uaa2e\uaa31\uaa32\uaa35\uaa36\uaa43\uaa4c\uaa7c\uaab0\uaab2-\uaab4\uaab7\uaab8\uaabe\uaabf\uaac1\uaaec\uaaed\uaaf6\uabe5\uabe8\uabed\ufb1e\ufe00-\ufe0f\ufe20-\ufe2f\U000101fd\U000102e0\U00010376-\U0001037a\U00010a01-\U00010a03\U00010a05\U00010a06\U00010a0c-\U00010a0f\U00010a38-\U00010a3a\U00010a3f\U00010ae5\U00010ae6\U00010d24-\U00010d27\U00010d69-\U00010d6d\U00010eab\U00010eac\U00010efa-\U00010eff\U00010f46-\U00010f50\U00010f82-\U00010f85\U00011001\U00011038-\U00011046\U00011070\U00011073\U00011074\U0001107f-\U00011081\U000110b3-\U000110b6\U000110b9\U000110ba\U000110c2\U00011100-\U00011102\U00011127-\U0001112b\U0001112d-\U00011134\U00011173\U00011180\U00011181\U000111b6-\U000111be\U000111c9-\U000111cc\U000111cf\U0001122f-\U00011231\U00011234\U00011236\U00011237\U0001123e\U00011241\U000112df\U000112e3-\U000112ea\U00011300\U00011301\U0001133b\U0001133c\U00011340\U00011366-\U0001136c\U00011370-\U00011374\U000113bb-\U000113c0\U000113ce\U000113d0\U000113d2\U000113e1\U000113e2\U00011438-\U0001143f\U00011442-\U00011444\U00011446\U0001145e\U000114b3-\U000114b8\U000114ba\U000114bf\U000114c0\U000114c2\U000114c3\U000115b2-\U000115b5\U000115bc\U000115bd\U000115bf\U000115c0\U000115dc\U000115dd\U00011633-\U0001163a\U0001163d\U0001163f\U00011640\U000116ab\U000116ad\U000116b0-\U000116b5\U000116b7\U0001171d\U0001171f\U00011722-\U00011725\U00011727-\U0001172b\U0001182f-\U00011837\U00011839\U0001183a\U0001193b\U0001193c\U0001193e\U00011943\U000119d4-\U000119d7\U000119da\U000119db\U000119e0\U00011a01-\U00011a0a\U00011a33-\U00011a38\U00011a3b-\U00011a3e\U00011a47\U00011a51-\U00011a56\U00011a59-\U00011a5b\U00011a8a-\U00011a96\U00011a98\U00011a99\U00011b60\U00011b62-\U00011b64\U00011b66\U00011c30-\U00011c36\U00011c38-\U00011c3d\U00011c3f\U00011c92-\U00011ca7\U00011caa-\U00011cb0\U00011cb2\U00011cb3\U00011cb5\U00011cb6\U00011d31-\U00011d36\U00011d3a\U00011d3c\U00011d3d\U00011d3f-\U00011d45\U00011d47\U00011d90\U00011d91\U00011d95\U00011d97\U00011ef3\U00011ef4\U00011f00\U00011f01\U00011f36-\U00011f3a\U00011f40\U00011f42\U00011f5a\U00013440\U00013447-\U00013455\U0001611e-\U00016129\U0001612d-\U0001612f\U00016af0-\U00016af4\U00016b30-\U00016b36\U00016f4f\U00016f8f-\U00016f92\U00016fe4\U0001bc9d\U0001bc9e\U0001cf00-\U0001cf2d\U0001cf30-\U0001cf46\U0001d167-\U0001d169\U0001d17b-\U0001d182\U0001d185-\U0001d18b\U0001d1aa-\U0001d1ad\U0001d242-\U0001d244\U0001da00-\U0001da36\U0001da3b-\U0001da6c\U0001da75\U0001da84\U0001da9b-\U0001da9f\U0001daa1-\U0001daaf\U0001e000-\U0001e006\U0001e008-\U0001e018\U0001e01b-\U0001e021\U0001e023\U0001e024\U0001e026-\U0001e02a\U0001e08f\U0001e130-\U0001e136\U0001e2ae\U0001e2ec-\U0001e2ef\U0001e4ec-\U0001e4ef\U0001e5ee\U0001e5ef\U0001e6e3\U0001e6e6\U0001e6ee\U0001e6ef\U0001e6f5\U0001e8d0-\U0001e8d6\U0001e944-\U0001e94a\U000e0100-\U000e01ef]*[\u0435\u0415])', '', 'g'))), NFC) ELSE normalize(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(translate(lower(reverse(regexp_replace(reverse(regexp_replace(normalize(value COLLATE "und-x-icu", NFD), E'([A-Za-z\u00aa\u00ba\u00c6\u00d0\u00d8\u00de\u00df\u00e6\u00f0\u00f8\u00fe\u0110\u0111\u0126\u0127\u0131-\u0133\u0138\u013f-\u0142\u0149-\u014b\u0152\u0153\u0166\u0167\u017f-\u019f\u01a2-\u01ae\u01b1-\u01cc\u01dd\u01e4\u01e5\u01f1-\u01f3\u01f6\u01f7\u021c\u021d\u0220-\u0225\u0234-\u02b8\u02e0-\u02e4\u0370-\u0373\u0376\u0377\u037a-\u037d\u037f\u0391-\u03a1\u03a3-\u03a9\u03b1-\u03c9\u03cf-\u03d2\u03d5-\u03e1\u03f0-\u03f5\u03f7-\u03ff\u1d00-\u1d2a\u1d2c-\u1d77\u1d79-\u1dbf\u1e9a\u1e9c-\u1e9f\u1efa-\u1eff\u2071\u207f\u2090-\u209c\u2132\u214e\u2183\u2184\u2c60-\u2c7f\ua722-\ua787\ua78b-\ua7dc\ua7f1-\ua7ff\uab30-\uab5a\uab5c-\uab69\ufb00-\ufb06\uff21-\uff3a\uff41-\uff5a\U00010780-\U00010785\U00010787-\U000107b0\U000107b2-\U000107ba\U0001df00-\U0001df1e\U0001df25-\U0001df2a])[\u0300-\u036f\u0483-\u0487\u0591-\u05bd\u05bf\u05c1\u05c2\u05c4\u05c5\u05c7\u0610-\u061a\u064b-\u065f\u0670\u06d6-\u06dc\u06df-\u06e4\u06e7\u06e8\u06ea-\u06ed\u0711\u0730-\u074a\u07a6-\u07b0\u07eb-\u07f3\u07fd\u0816-\u0819\u081b-\u0823\u0825-\u0827\u0829-\u082d\u0859-\u085b\u0897-\u089f\u08ca-\u08e1\u08e3-\u0902\u093a\u093c\u0941-\u0948\u094d\u0951-\u0957\u0962\u0963\u0981\u09bc\u09c1-\u09c4\u09cd\u09e2\u09e3\u09fe\u0a01\u0a02\u0a3c\u0a41\u0a42\u0a47\u0a48\u0a4b-\u0a4d\u0a51\u0a70\u0a71\u0a75\u0a81\u0a82\u0abc\u0ac1-\u0ac5\u0ac7\u0ac8\u0acd\u0ae2\u0ae3\u0afa-\u0aff\u0b01\u0b3c\u0b3f\u0b41-\u0b44\u0b4d\u0b55\u0b56\u0b62\u0b63\u0b82\u0bc0\u0bcd\u0c00\u0c04\u0c3c\u0c3e-\u0c40\u0c46-\u0c48\u0c4a-\u0c4d\u0c55\u0c56\u0c62\u0c63\u0c81\u0cbc\u0cbf\u0cc6\u0ccc\u0ccd\u0ce2\u0ce3\u0d00\u0d01\u0d3b\u0d3c\u0d41-\u0d44\u0d4d\u0d62\u0d63\u0d81\u0dca\u0dd2-\u0dd4\u0dd6\u0e31\u0e34-\u0e3a\u0e47-\u0e4e\u0eb1\u0eb4-\u0ebc\u0ec8-\u0ece\u0f18\u0f19\u0f35\u0f37\u0f39\u0f71-\u0f7e\u0f80-\u0f84\u0f86\u0f87\u0f8d-\u0f97\u0f99-\u0fbc\u0fc6\u102d-\u1030\u1032-\u1037\u1039\u103a\u103d\u103e\u1058\u1059\u105e-\u1060\u1071-\u1074\u1082\u1085\u1086\u108d\u109d\u135d-\u135f\u1712-\u1714\u1732\u1733\u1752\u1753\u1772\u1773\u17b4\u17b5\u17b7-\u17bd\u17c6\u17c9-\u17d3\u17dd\u180b-\u180d\u180f\u1885\u1886\u18a9\u1920-\u1922\u1927\u1928\u1932\u1939-\u193b\u1a17\u1a18\u1a1b\u1a56\u1a58-\u1a5e\u1a60\u1a62\u1a65-\u1a6c\u1a73-\u1a7c\u1a7f\u1ab0-\u1abd\u1abf-\u1add\u1ae0-\u1aeb\u1b00-\u1b03\u1b34\u1b36-\u1b3a\u1b3c\u1b42\u1b6b-\u1b73\u1b80\u1b81\u1ba2-\u1ba5\u1ba8\u1ba9\u1bab-\u1bad\u1be6\u1be8\u1be9\u1bed\u1bef-\u1bf1\u1c2c-\u1c33\u1c36\u1c37\u1cd0-\u1cd2\u1cd4-\u1ce0\u1ce2-\u1ce8\u1ced\u1cf4\u1cf8\u1cf9\u1dc0-\u1dff\u20d0-\u20dc\u20e1\u20e5-\u20f0\u2cef-\u2cf1\u2d7f\u2de0-\u2dff\u302a-\u302d\u3099\u309a\ua66f\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1\ua802\ua806\ua80b\ua825\ua826\ua82c\ua8c4\ua8c5\ua8e0-\ua8f1\ua8ff\ua926-\ua92d\ua947-\ua951\ua980-\ua982\ua9b3\ua9b6-\ua9b9\ua9bc\ua9bd\ua9e5\uaa29-\uaa2e\uaa31\uaa32\uaa35\uaa36\uaa43\uaa4c\uaa7c\uaab0\uaab2-\uaab4\uaab7\uaab8\uaabe\uaabf\uaac1\uaaec\uaaed\uaaf6\uabe5\uabe8\uabed\ufb1e\ufe00-\ufe0f\ufe20-\ufe2f\U000101fd\U000102e0\U00010376-\U0001037a\U00010a01-\U00010a03\U00010a05\U00010a06\U00010a0c-\U00010a0f\U00010a38-\U00010a3a\U00010a3f\U00010ae5\U00010ae6\U00010d24-\U00010d27\U00010d69-\U00010d6d\U00010eab\U00010eac\U00010efa-\U00010eff\U00010f46-\U00010f50\U00010f82-\U00010f85\U00011001\U00011038-\U00011046\U00011070\U00011073\U00011074\U0001107f-\U00011081\U000110b3-\U000110b6\U000110b9\U000110ba\U000110c2\U00011100-\U00011102\U00011127-\U0001112b\U0001112d-\U00011134\U00011173\U00011180\U00011181\U000111b6-\U000111be\U000111c9-\U000111cc\U000111cf\U0001122f-\U00011231\U00011234\U00011236\U00011237\U0001123e\U00011241\U000112df\U000112e3-\U000112ea\U00011300\U00011301\U0001133b\U0001133c\U00011340\U00011366-\U0001136c\U00011370-\U00011374\U000113bb-\U000113c0\U000113ce\U000113d0\U000113d2\U000113e1\U000113e2\U00011438-\U0001143f\U00011442-\U00011444\U00011446\U0001145e\U000114b3-\U000114b8\U000114ba\U000114bf\U000114c0\U000114c2\U000114c3\U000115b2-\U000115b5\U000115bc\U000115bd\U000115bf\U000115c0\U000115dc\U000115dd\U00011633-\U0001163a\U0001163d\U0001163f\U00011640\U000116ab\U000116ad\U000116b0-\U000116b5\U000116b7\U0001171d\U0001171f\U00011722-\U00011725\U00011727-\U0001172b\U0001182f-\U00011837\U00011839\U0001183a\U0001193b\U0001193c\U0001193e\U00011943\U000119d4-\U000119d7\U000119da\U000119db\U000119e0\U00011a01-\U00011a0a\U00011a33-\U00011a38\U00011a3b-\U00011a3e\U00011a47\U00011a51-\U00011a56\U00011a59-\U00011a5b\U00011a8a-\U00011a96\U00011a98\U00011a99\U00011b60\U00011b62-\U00011b64\U00011b66\U00011c30-\U00011c36\U00011c38-\U00011c3d\U00011c3f\U00011c92-\U00011ca7\U00011caa-\U00011cb0\U00011cb2\U00011cb3\U00011cb5\U00011cb6\U00011d31-\U00011d36\U00011d3a\U00011d3c\U00011d3d\U00011d3f-\U00011d45\U00011d47\U00011d90\U00011d91\U00011d95\U00011d97\U00011ef3\U00011ef4\U00011f00\U00011f01\U00011f36-\U00011f3a\U00011f40\U00011f42\U00011f5a\U00013440\U00013447-\U00013455\U0001611e-\U00016129\U0001612d-\U0001612f\U00016af0-\U00016af4\U00016b30-\U00016b36\U00016f4f\U00016f8f-\U00016f92\U00016fe4\U0001bc9d\U0001bc9e\U0001cf00-\U0001cf2d\U0001cf30-\U0001cf46\U0001d167-\U0001d169\U0001d17b-\U0001d182\U0001d185-\U0001d18b\U0001d1aa-\U0001d1ad\U0001d242-\U0001d244\U0001da00-\U0001da36\U0001da3b-\U0001da6c\U0001da75\U0001da84\U0001da9b-\U0001da9f\U0001daa1-\U0001daaf\U0001e000-\U0001e006\U0001e008-\U0001e018\U0001e01b-\U0001e021\U0001e023\U0001e024\U0001e026-\U0001e02a\U0001e08f\U0001e130-\U0001e136\U0001e2ae\U0001e2ec-\U0001e2ef\U0001e4ec-\U0001e4ef\U0001e5ee\U0001e5ef\U0001e6e3\U0001e6e6\U0001e6ee\U0001e6ef\U0001e6f5\U0001e8d0-\U0001e8d6\U0001e944-\U0001e94a\U000e0100-\U000e01ef]+', E'\x5c1', 'g')), E'\u0308(\x3f=[\u0300-\u036f\u0483-\u0487\u0591-\u05bd\u05bf\u05c1\u05c2\u05c4\u05c5\u05c7\u0610-\u061a\u064b-\u065f\u0670\u06d6-\u06dc\u06df-\u06e4\u06e7\u06e8\u06ea-\u06ed\u0711\u0730-\u074a\u07a6-\u07b0\u07eb-\u07f3\u07fd\u0816-\u0819\u081b-\u0823\u0825-\u0827\u0829-\u082d\u0859-\u085b\u0897-\u089f\u08ca-\u08e1\u08e3-\u0902\u093a\u093c\u0941-\u0948\u094d\u0951-\u0957\u0962\u0963\u0981\u09bc\u09c1-\u09c4\u09cd\u09e2\u09e3\u09fe\u0a01\u0a02\u0a3c\u0a41\u0a42\u0a47\u0a48\u0a4b-\u0a4d\u0a51\u0a70\u0a71\u0a75\u0a81\u0a82\u0abc\u0ac1-\u0ac5\u0ac7\u0ac8\u0acd\u0ae2\u0ae3\u0afa-\u0aff\u0b01\u0b3c\u0b3f\u0b41-\u0b44\u0b4d\u0b55\u0b56\u0b62\u0b63\u0b82\u0bc0\u0bcd\u0c00\u0c04\u0c3c\u0c3e-\u0c40\u0c46-\u0c48\u0c4a-\u0c4d\u0c55\u0c56\u0c62\u0c63\u0c81\u0cbc\u0cbf\u0cc6\u0ccc\u0ccd\u0ce2\u0ce3\u0d00\u0d01\u0d3b\u0d3c\u0d41-\u0d44\u0d4d\u0d62\u0d63\u0d81\u0dca\u0dd2-\u0dd4\u0dd6\u0e31\u0e34-\u0e3a\u0e47-\u0e4e\u0eb1\u0eb4-\u0ebc\u0ec8-\u0ece\u0f18\u0f19\u0f35\u0f37\u0f39\u0f71-\u0f7e\u0f80-\u0f84\u0f86\u0f87\u0f8d-\u0f97\u0f99-\u0fbc\u0fc6\u102d-\u1030\u1032-\u1037\u1039\u103a\u103d\u103e\u1058\u1059\u105e-\u1060\u1071-\u1074\u1082\u1085\u1086\u108d\u109d\u135d-\u135f\u1712-\u1714\u1732\u1733\u1752\u1753\u1772\u1773\u17b4\u17b5\u17b7-\u17bd\u17c6\u17c9-\u17d3\u17dd\u180b-\u180d\u180f\u1885\u1886\u18a9\u1920-\u1922\u1927\u1928\u1932\u1939-\u193b\u1a17\u1a18\u1a1b\u1a56\u1a58-\u1a5e\u1a60\u1a62\u1a65-\u1a6c\u1a73-\u1a7c\u1a7f\u1ab0-\u1abd\u1abf-\u1add\u1ae0-\u1aeb\u1b00-\u1b03\u1b34\u1b36-\u1b3a\u1b3c\u1b42\u1b6b-\u1b73\u1b80\u1b81\u1ba2-\u1ba5\u1ba8\u1ba9\u1bab-\u1bad\u1be6\u1be8\u1be9\u1bed\u1bef-\u1bf1\u1c2c-\u1c33\u1c36\u1c37\u1cd0-\u1cd2\u1cd4-\u1ce0\u1ce2-\u1ce8\u1ced\u1cf4\u1cf8\u1cf9\u1dc0-\u1dff\u20d0-\u20dc\u20e1\u20e5-\u20f0\u2cef-\u2cf1\u2d7f\u2de0-\u2dff\u302a-\u302d\u3099\u309a\ua66f\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1\ua802\ua806\ua80b\ua825\ua826\ua82c\ua8c4\ua8c5\ua8e0-\ua8f1\ua8ff\ua926-\ua92d\ua947-\ua951\ua980-\ua982\ua9b3\ua9b6-\ua9b9\ua9bc\ua9bd\ua9e5\uaa29-\uaa2e\uaa31\uaa32\uaa35\uaa36\uaa43\uaa4c\uaa7c\uaab0\uaab2-\uaab4\uaab7\uaab8\uaabe\uaabf\uaac1\uaaec\uaaed\uaaf6\uabe5\uabe8\uabed\ufb1e\ufe00-\ufe0f\ufe20-\ufe2f\U000101fd\U000102e0\U00010376-\U0001037a\U00010a01-\U00010a03\U00010a05\U00010a06\U00010a0c-\U00010a0f\U00010a38-\U00010a3a\U00010a3f\U00010ae5\U00010ae6\U00010d24-\U00010d27\U00010d69-\U00010d6d\U00010eab\U00010eac\U00010efa-\U00010eff\U00010f46-\U00010f50\U00010f82-\U00010f85\U00011001\U00011038-\U00011046\U00011070\U00011073\U00011074\U0001107f-\U00011081\U000110b3-\U000110b6\U000110b9\U000110ba\U000110c2\U00011100-\U00011102\U00011127-\U0001112b\U0001112d-\U00011134\U00011173\U00011180\U00011181\U000111b6-\U000111be\U000111c9-\U000111cc\U000111cf\U0001122f-\U00011231\U00011234\U00011236\U00011237\U0001123e\U00011241\U000112df\U000112e3-\U000112ea\U00011300\U00011301\U0001133b\U0001133c\U00011340\U00011366-\U0001136c\U00011370-\U00011374\U000113bb-\U000113c0\U000113ce\U000113d0\U000113d2\U000113e1\U000113e2\U00011438-\U0001143f\U00011442-\U00011444\U00011446\U0001145e\U000114b3-\U000114b8\U000114ba\U000114bf\U000114c0\U000114c2\U000114c3\U000115b2-\U000115b5\U000115bc\U000115bd\U000115bf\U000115c0\U000115dc\U000115dd\U00011633-\U0001163a\U0001163d\U0001163f\U00011640\U000116ab\U000116ad\U000116b0-\U000116b5\U000116b7\U0001171d\U0001171f\U00011722-\U00011725\U00011727-\U0001172b\U0001182f-\U00011837\U00011839\U0001183a\U0001193b\U0001193c\U0001193e\U00011943\U000119d4-\U000119d7\U000119da\U000119db\U000119e0\U00011a01-\U00011a0a\U00011a33-\U00011a38\U00011a3b-\U00011a3e\U00011a47\U00011a51-\U00011a56\U00011a59-\U00011a5b\U00011a8a-\U00011a96\U00011a98\U00011a99\U00011b60\U00011b62-\U00011b64\U00011b66\U00011c30-\U00011c36\U00011c38-\U00011c3d\U00011c3f\U00011c92-\U00011ca7\U00011caa-\U00011cb0\U00011cb2\U00011cb3\U00011cb5\U00011cb6\U00011d31-\U00011d36\U00011d3a\U00011d3c\U00011d3d\U00011d3f-\U00011d45\U00011d47\U00011d90\U00011d91\U00011d95\U00011d97\U00011ef3\U00011ef4\U00011f00\U00011f01\U00011f36-\U00011f3a\U00011f40\U00011f42\U00011f5a\U00013440\U00013447-\U00013455\U0001611e-\U00016129\U0001612d-\U0001612f\U00016af0-\U00016af4\U00016b30-\U00016b36\U00016f4f\U00016f8f-\U00016f92\U00016fe4\U0001bc9d\U0001bc9e\U0001cf00-\U0001cf2d\U0001cf30-\U0001cf46\U0001d167-\U0001d169\U0001d17b-\U0001d182\U0001d185-\U0001d18b\U0001d1aa-\U0001d1ad\U0001d242-\U0001d244\U0001da00-\U0001da36\U0001da3b-\U0001da6c\U0001da75\U0001da84\U0001da9b-\U0001da9f\U0001daa1-\U0001daaf\U0001e000-\U0001e006\U0001e008-\U0001e018\U0001e01b-\U0001e021\U0001e023\U0001e024\U0001e026-\U0001e02a\U0001e08f\U0001e130-\U0001e136\U0001e2ae\U0001e2ec-\U0001e2ef\U0001e4ec-\U0001e4ef\U0001e5ee\U0001e5ef\U0001e6e3\U0001e6e6\U0001e6ee\U0001e6ef\U0001e6f5\U0001e8d0-\U0001e8d6\U0001e944-\U0001e94a\U000e0100-\U000e01ef]*[\u0435\u0415])', '', 'g'))), CASE WHEN value COLLATE "und-x-icu" !~ E'[\u13a0-\u13f5\u13f8-\u13fd\u1c80-\u1c89\ua7cb\ua7cc\ua7ce\ua7d2\ua7d4\ua7da\ua7dc\uab70-\uabbf\uff10-\uff19\uff21-\uff3a\uff41-\uff5a\U00010d50-\U00010d65\U00016ea0-\U00016eb8]' THEN E'\u00b5\u00f8\u0111\u0142\u017f\u0345\u03c2\u03d0\u03d1\u03d5\u03d6\u03f0\u03f1\u03f5' WHEN value COLLATE "und-x-icu" !~ E'[\u13a0-\u13f5\u13f8-\u13fd\u1c80-\u1c89\ua7cb\ua7cc\ua7ce\ua7d2\ua7d4\ua7da\ua7dc\uab70-\uabbf\U00010d50-\U00010d65\U00016ea0-\U00016eb8]' THEN E'\u00b5\u00f8\u0111\u0142\u017f\u0345\u03c2\u03d0\u03d1\u03d5\u03d6\u03f0\u03f1\u03f5\uff10\uff11\uff12\uff13\uff14\uff15\uff16\uff17\uff18\uff19\uff41\uff42\uff43\uff44\uff45\uff46\uff47\uff48\uff49\uff4a\uff4b\uff4c\uff4d\uff4e\uff4f\uff50\uff51\uff52\uff53\uff54\uff55\uff56\uff57\uff58\uff59\uff5a' ELSE E'\u00b5\u00f8\u0111\u0142\u017f\u0345\u03c2\u03d0\u03d1\u03d5\u03d6\u03f0\u03f1\u03f5\uff10\uff11\uff12\uff13\uff14\uff15\uff16\uff17\uff18\uff19\uff41\uff42\uff43\uff44\uff45\uff46\uff47\uff48\uff49\uff4a\uff4b\uff4c\uff4d\uff4e\uff4f\uff50\uff51\uff52\uff53\uff54\uff55\uff56\uff57\uff58\uff59\uff5a\u13f8\u13f9\u13fa\u13fb\u13fc\u13fd\u1c80\u1c81\u1c82\u1c83\u1c84\u1c85\u1c86\u1c87\u1c88\u1c89\ua7cb\ua7cc\ua7ce\ua7d2\ua7d4\ua7da\ua7dc\uab70\uab71\uab72\uab73\uab74\uab75\uab76\uab77\uab78\uab79\uab7a\uab7b\uab7c\uab7d\uab7e\uab7f\uab80\uab81\uab82\uab83\uab84\uab85\uab86\uab87\uab88\uab89\uab8a\uab8b\uab8c\uab8d\uab8e\uab8f\uab90\uab91\uab92\uab93\uab94\uab95\uab96\uab97\uab98\uab99\uab9a\uab9b\uab9c\uab9d\uab9e\uab9f\uaba0\uaba1\uaba2\uaba3\uaba4\uaba5\uaba6\uaba7\uaba8\uaba9\uabaa\uabab\uabac\uabad\uabae\uabaf\uabb0\uabb1\uabb2\uabb3\uabb4\uabb5\uabb6\uabb7\uabb8\uabb9\uabba\uabbb\uabbc\uabbd\uabbe\uabbf\U00010d50\U00010d51\U00010d52\U00010d53\U00010d54\U00010d55\U00010d56\U00010d57\U00010d58\U00010d59\U00010d5a\U00010d5b\U00010d5c\U00010d5d\U00010d5e\U00010d5f\U00010d60\U00010d61\U00010d62\U00010d63\U00010d64\U00010d65\U00016ea0\U00016ea1\U00016ea2\U00016ea3\U00016ea4\U00016ea5\U00016ea6\U00016ea7\U00016ea8\U00016ea9\U00016eaa\U00016eab\U00016eac\U00016ead\U00016eae\U00016eaf\U00016eb0\U00016eb1\U00016eb2\U00016eb3\U00016eb4\U00016eb5\U00016eb6\U00016eb7\U00016eb8' END, E'\u03bcodls\u03b9\u03c3\u03b2\u03b8\u03c6\u03c0\u03ba\u03c1\u03b50123456789abcdefghijklmnopqrstuvwxyz\u13f0\u13f1\u13f2\u13f3\u13f4\u13f5\u0432\u0434\u043e\u0441\u0442\u0442\u044a\u0463\ua64b\u1c8a\u0264\ua7cd\ua7cf\ua7d3\ua7d5\ua7db\u019b\u13a0\u13a1\u13a2\u13a3\u13a4\u13a5\u13a6\u13a7\u13a8\u13a9\u13aa\u13ab\u13ac\u13ad\u13ae\u13af\u13b0\u13b1\u13b2\u13b3\u13b4\u13b5\u13b6\u13b7\u13b8\u13b9\u13ba\u13bb\u13bc\u13bd\u13be\u13bf\u13c0\u13c1\u13c2\u13c3\u13c4\u13c5\u13c6\u13c7\u13c8\u13c9\u13ca\u13cb\u13cc\u13cd\u13ce\u13cf\u13d0\u13d1\u13d2\u13d3\u13d4\u13d5\u13d6\u13d7\u13d8\u13d9\u13da\u13db\u13dc\u13dd\u13de\u13df\u13e0\u13e1\u13e2\u13e3\u13e4\u13e5\u13e6\u13e7\u13e8\u13e9\u13ea\u13eb\u13ec\u13ed\u13ee\u13ef\U00010d70\U00010d71\U00010d72\U00010d73\U00010d74\U00010d75\U00010d76\U00010d77\U00010d78\U00010d79\U00010d7a\U00010d7b\U00010d7c\U00010d7d\U00010d7e\U00010d7f\U00010d80\U00010d81\U00010d82\U00010d83\U00010d84\U00010d85\U00016ebb\U00016ebc\U00016ebd\U00016ebe\U00016ebf\U00016ec0\U00016ec1\U00016ec2\U00016ec3\U00016ec4\U00016ec5\U00016ec6\U00016ec7\U00016ec8\U00016ec9\U00016eca\U00016ecb\U00016ecc\U00016ecd\U00016ece\U00016ecf\U00016ed0\U00016ed1\U00016ed2\U00016ed3'), E'\u00df', E'ss'), E'\u0149', E'\u02bcn'), E'\u0587', E'\u0565\u0582'), E'\u1e9a', E'a\u02be'), E'\ufb00', E'ff'), E'\ufb01', E'fi'), E'\ufb02', E'fl'), E'\ufb03', E'ffi'), E'\ufb04', E'ffl'), E'\ufb05', E'st'), E'\ufb06', E'st'), E'\ufb13', E'\u0574\u0576'), E'\ufb14', E'\u0574\u0565'), E'\ufb15', E'\u0574\u056b'), E'\ufb16', E'\u057e\u0576'), E'\ufb17', E'\u0574\u056d'), NFC) END COLLATE "default";

CREATE FUNCTION {{schema}}.lexical_text(value TEXT) RETURNS TEXT
LANGUAGE SQL IMMUTABLE PARALLEL SAFE
RETURN regexp_replace({{schema}}.match_text(value),'[[:punct:][:space:]]+',' ','g');

-- A derived index must not make accepted text unwriteable or unrestorable.
-- Oversized token vectors are omitted; retained text stays exact.
-- EXCEPTION changes transaction state; only stored-column writes call this function.
CREATE FUNCTION {{schema}}.lexical_vector(value TEXT) RETURNS TSVECTOR
LANGUAGE plpgsql IMMUTABLE PARALLEL UNSAFE AS $$
BEGIN
    RETURN to_tsvector('pg_catalog.simple', {{schema}}.lexical_text(value));
EXCEPTION WHEN program_limit_exceeded THEN
    RETURN NULL;
END;
$$;

-- The PostgreSQL identity follows the same logical vault through export and
-- restore.
-- Foreign keys can be deferred during logical import. Ordinary writers keep
-- immediate checks, apart from the existing explicitly deferred references.
CREATE TABLE {{schema}}.vault_metadata (
    singleton      SMALLINT PRIMARY KEY,
    vault_uid      UUID NOT NULL UNIQUE,
    schema_version INTEGER NOT NULL,
    schema_fingerprint TEXT COLLATE "C" NOT NULL,
    primary_storage_bound BOOLEAN NOT NULL DEFAULT FALSE
);

-- Allocation is transactional: audit replay requires consecutive committed IDs.
-- Keep the high-water mark even when the highest node is deleted.
CREATE TABLE {{schema}}.node_allocation (
    singleton SMALLINT PRIMARY KEY,
    high_water BIGINT NOT NULL
);
-- Text uses SQLite byte order, independent of the database locale.
CREATE TABLE {{schema}}.nodes (
    id                 BIGINT PRIMARY KEY,
    parent_id          BIGINT REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    name               TEXT COLLATE "C" NOT NULL,
    kind               TEXT COLLATE "C" NOT NULL,
    current_version_id TEXT COLLATE "C",
    revision           BIGINT NOT NULL DEFAULT 1,
    created_at         TEXT COLLATE "C" NOT NULL,
    modified_at        TEXT COLLATE "C" NOT NULL,
    trashed_at         TEXT COLLATE "C",
    trash_parent       BIGINT REFERENCES {{schema}}.nodes(id) ON DELETE SET NULL DEFERRABLE INITIALLY IMMEDIATE,
    trash_name         TEXT COLLATE "C"
);
CREATE UNIQUE INDEX one_root ON {{schema}}.nodes((1)) WHERE parent_id IS NULL;
CREATE UNIQUE INDEX live_sibling_names ON {{schema}}.nodes(parent_id, name)
    WHERE trashed_at IS NULL;
CREATE INDEX nodes_parent ON {{schema}}.nodes(parent_id);
CREATE INDEX nodes_parent_name_id ON {{schema}}.nodes(parent_id, name, id);
-- Cover dirs-first pages and counts; trashed_at covers SQLite, id covers PostgreSQL.
CREATE INDEX nodes_live_children ON {{schema}}.nodes(parent_id, kind, name, trashed_at, id)
    WHERE trashed_at IS NULL;
CREATE INDEX nodes_live_modified ON {{schema}}.nodes(modified_at DESC, name, id)
    WHERE trashed_at IS NULL;
-- Lets a flat root's first catalog page prove the name bound without a scan.
CREATE INDEX nodes_live_oversized_file_names ON {{schema}}.nodes(parent_id)
    WHERE trashed_at IS NULL AND kind='file' AND length(name)>255;
CREATE INDEX nodes_trashed ON {{schema}}.nodes(trashed_at) WHERE trashed_at IS NOT NULL;

CREATE TABLE {{schema}}.blobs (
    hash       TEXT COLLATE "C" PRIMARY KEY,
    size       BIGINT NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL
);

-- SHA-256 owns content identity; MD5 is auxiliary interoperability metadata.
CREATE TABLE {{schema}}.blob_checksums (
    blob_sha256 TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.blobs(hash) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    md5         TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.content_versions (
    version_id              TEXT COLLATE "C" PRIMARY KEY,
    node_id                 BIGINT NOT NULL REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    blob_hash               TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE,
    size                    BIGINT NOT NULL,
    mime_type BYTEA,
    query_mime_family       TEXT COLLATE "C",
    recorded_at             TEXT COLLATE "C" NOT NULL,
    node_revision           BIGINT NOT NULL,
    introduced_operation_id TEXT COLLATE "C" NOT NULL,
    transition_kind         TEXT COLLATE "C" NOT NULL,
    source_version_id       TEXT COLLATE "C" REFERENCES {{schema}}.content_versions(version_id)
        DEFERRABLE INITIALLY DEFERRED,
    UNIQUE (node_id, node_revision),
    UNIQUE (node_id, introduced_operation_id),
    UNIQUE (node_id, version_id)
);
ALTER TABLE {{schema}}.nodes ADD FOREIGN KEY (id, current_version_id)
    REFERENCES {{schema}}.content_versions(node_id, version_id)
    DEFERRABLE INITIALLY DEFERRED;
CREATE INDEX content_versions_node ON {{schema}}.content_versions(node_id, node_revision DESC);
CREATE INDEX content_versions_blob ON {{schema}}.content_versions(blob_hash);
CREATE INDEX content_versions_source ON {{schema}}.content_versions(source_version_id)
    WHERE source_version_id IS NOT NULL;

-- Canonical audit records and their projections retain the shared store's
-- content hashes and typed JSON. Validation stays in the Go audit owner.
CREATE TABLE {{schema}}.audit_records (
    digest             TEXT COLLATE "C" PRIMARY KEY,
    kind               TEXT COLLATE "C" NOT NULL,
    operation_id       TEXT COLLATE "C",
    operation_sequence BIGINT,
    scope_id           TEXT COLLATE "C",
    entry_count        BIGINT,
    event_id           TEXT COLLATE "C",
    event_ordinal      BIGINT,
    node_id            BIGINT,
    record_json        TEXT COLLATE "C" NOT NULL
);
CREATE UNIQUE INDEX audit_record_event
    ON {{schema}}.audit_records(event_id) WHERE event_id IS NOT NULL;
CREATE INDEX audit_record_event_node
    ON {{schema}}.audit_records(node_id, operation_sequence, event_ordinal, event_id) WHERE kind = 'event';
CREATE INDEX audit_record_event_scope
    ON {{schema}}.audit_records(scope_id, operation_sequence, event_ordinal, event_id) WHERE kind = 'event';
CREATE UNIQUE INDEX audit_record_mutation_operation
    ON {{schema}}.audit_records(operation_id) WHERE kind = 'canonical_mutation';
CREATE UNIQUE INDEX audit_record_mutation_sequence
    ON {{schema}}.audit_records(operation_sequence) WHERE kind = 'canonical_mutation';
CREATE UNIQUE INDEX audit_record_scope_entry
    ON {{schema}}.audit_records(scope_id, entry_count) WHERE kind = 'scope_chain_entry';
CREATE UNIQUE INDEX audit_record_allocation_operation
    ON {{schema}}.audit_records(operation_id) WHERE kind = 'allocation_entry';
CREATE UNIQUE INDEX audit_record_allocation_sequence
    ON {{schema}}.audit_records(operation_sequence) WHERE kind = 'allocation_entry';
CREATE UNIQUE INDEX audit_record_single_genesis
    ON {{schema}}.audit_records(kind) WHERE kind IN (
        'topology_genesis', 'attached_metadata_genesis', 'allocation_genesis'
    );

CREATE TABLE {{schema}}.audit_authority (
    singleton                     SMALLINT PRIMARY KEY,
    lineage_id                    TEXT COLLATE "C" NOT NULL UNIQUE,
    operation_sequence_high_water BIGINT NOT NULL,
    allocation_genesis_digest     TEXT COLLATE "C" NOT NULL UNIQUE REFERENCES {{schema}}.audit_records(digest)
        DEFERRABLE INITIALLY DEFERRED,
    allocation_entry_count        BIGINT NOT NULL,
    allocation_head               TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.audit_records(digest)
        DEFERRABLE INITIALLY DEFERRED
);
CREATE TABLE {{schema}}.audit_scopes (
    scope_id            TEXT COLLATE "C" PRIMARY KEY,
    target_node_id      BIGINT NOT NULL REFERENCES {{schema}}.nodes(id) DEFERRABLE INITIALLY IMMEDIATE,
    enable_operation_id TEXT COLLATE "C" NOT NULL UNIQUE,
    entry_count         BIGINT NOT NULL,
    chain_head          TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.audit_records(digest)
        DEFERRABLE INITIALLY DEFERRED
);
CREATE TABLE {{schema}}.audit_baselines (
    digest         TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.audit_records(digest)
        DEFERRABLE INITIALLY DEFERRED,
    scope_id       TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.audit_scopes(scope_id)
        DEFERRABLE INITIALLY DEFERRED,
    target_node_id BIGINT NOT NULL REFERENCES {{schema}}.nodes(id) DEFERRABLE INITIALLY IMMEDIATE,
    operation_id   TEXT COLLATE "C" NOT NULL,
    UNIQUE (scope_id, target_node_id, operation_id)
);
CREATE TABLE {{schema}}.audit_memberships (
    scope_id        TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.audit_scopes(scope_id)
        DEFERRABLE INITIALLY DEFERRED,
    node_id         BIGINT NOT NULL REFERENCES {{schema}}.nodes(id) DEFERRABLE INITIALLY IMMEDIATE,
    baseline_digest TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.audit_baselines(digest)
        DEFERRABLE INITIALLY DEFERRED,
    PRIMARY KEY (scope_id, node_id)
);
CREATE INDEX audit_membership_node ON {{schema}}.audit_memberships(node_id);

-- Audit baselines and photo re-export decisions share these catalogs. Mutation
-- and publication remain in Go; these tables do not enable a complete photo store.

CREATE TABLE {{schema}}.ingests (
    id          TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    started_at  TEXT COLLATE "C" NOT NULL,
    -- Provenance permits NUL; preserve canonical strings as bytes.
    source_kind BYTEA NOT NULL,
    source_desc BYTEA NOT NULL
);

CREATE TABLE {{schema}}.provenance (
    identity       TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    node_id        BIGINT NOT NULL REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    ingest_id      TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.ingests(id) DEFERRABLE INITIALLY IMMEDIATE,
    original_path  BYTEA NOT NULL,
    original_mtime TEXT COLLATE "C",
    supersedes     TEXT COLLATE "C" REFERENCES {{schema}}.provenance(identity)
        DEFERRABLE INITIALLY DEFERRED
);

CREATE TABLE {{schema}}.provenance_version_bindings (
    provenance_identity TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.provenance(identity) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    content_version_id  TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    observed_at         TEXT COLLATE "C" NOT NULL,
    basis_ref           TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (provenance_identity, content_version_id)
);
CREATE INDEX provenance_version_bindings_version
    ON {{schema}}.provenance_version_bindings(content_version_id);

CREATE TABLE {{schema}}.derivative_purge_suppressions (
    source_sha256        TEXT COLLATE "C" NOT NULL,
    profile_fingerprint  TEXT COLLATE "C" NOT NULL,
    build_id             TEXT COLLATE "C" NOT NULL,
    purged_at            TEXT COLLATE "C" NOT NULL,
    active               BIGINT NOT NULL,
    superseded_at        TEXT COLLATE "C",
    superseding_build_id TEXT COLLATE "C",
    PRIMARY KEY (source_sha256, profile_fingerprint, build_id)
);

CREATE TABLE {{schema}}.source_metadata_generations (
    generation_id        TEXT COLLATE "C" PRIMARY KEY,
    source_sha256        TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.blobs(hash) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    contract_version     TEXT COLLATE "C" NOT NULL,
    extractor_fingerprint TEXT COLLATE "C" NOT NULL,
    canonical_json       BYTEA NOT NULL,
    pdf_query_facts      JSONB NOT NULL,
    checksum             TEXT COLLATE "C" NOT NULL,
    created_at           TEXT COLLATE "C" NOT NULL,
    UNIQUE (source_sha256, contract_version, extractor_fingerprint),
    UNIQUE (source_sha256, generation_id)
);

CREATE TABLE {{schema}}.source_metadata_heads (
    source_sha256 TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.blobs(hash) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    generation_id TEXT COLLATE "C" NOT NULL UNIQUE
        REFERENCES {{schema}}.source_metadata_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    published_at TEXT COLLATE "C" NOT NULL,
    FOREIGN KEY (source_sha256, generation_id)
        REFERENCES {{schema}}.source_metadata_generations(source_sha256, generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE {{schema}}.photo_technical_metadata (
    generation_id          TEXT COLLATE "C" PRIMARY KEY
        REFERENCES {{schema}}.source_metadata_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    camera_make            BYTEA,
    camera_model           BYTEA,
    body_serial_number     BYTEA,
    lens_make              BYTEA,
    lens_model             BYTEA,
    camera_make_folded     BYTEA NOT NULL DEFAULT '',
    camera_model_folded    BYTEA NOT NULL DEFAULT '',
    lens_make_folded       BYTEA NOT NULL DEFAULT '',
    lens_model_folded      BYTEA NOT NULL DEFAULT '',
    iso                    BIGINT,
    exposure_time_seconds  DOUBLE PRECISION,
    f_number               DOUBLE PRECISION,
    exposure_bias_ev       DOUBLE PRECISION,
    focal_length_mm        DOUBLE PRECISION,
    width_px               BIGINT,
    height_px              BIGINT,
    capture_time           TEXT COLLATE "C",
    capture_time_raw       BYTEA,
    capture_time_precision TEXT COLLATE "C",
    capture_time_timezone  TEXT COLLATE "C",
    capture_time_offset    TEXT COLLATE "C",
    capture_sort_key       TEXT COLLATE "C" NOT NULL DEFAULT '',
    capture_date           TEXT COLLATE "C" NOT NULL DEFAULT '',
    orientation            BIGINT,
    latitude               DOUBLE PRECISION,
    longitude              DOUBLE PRECISION,
    location_label         BYTEA
);

CREATE TABLE {{schema}}.tags (
    id       TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    name     TEXT COLLATE "C" NOT NULL UNIQUE,
    revision BIGINT NOT NULL DEFAULT 1,
    assignment_count BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE {{schema}}.node_tags (
    node_id BIGINT NOT NULL REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    tag_id  TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.tags(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    PRIMARY KEY (node_id, tag_id)
);

CREATE TABLE {{schema}}.node_supersessions (
    successor_node_id BIGINT NOT NULL REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE,
    predecessor_node_id BIGINT NOT NULL REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE,
    note BYTEA NOT NULL DEFAULT ''::bytea,
    recorded_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (successor_node_id, predecessor_node_id)
);

CREATE TABLE {{schema}}.node_effective_windows (
    node_id BIGINT PRIMARY KEY REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE,
    effective_from TEXT COLLATE "C",
    effective_to TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.photo_assets (
    asset_id                  TEXT COLLATE "C" PRIMARY KEY,
    kind                      TEXT COLLATE "C" NOT NULL,
    revision                  BIGINT NOT NULL DEFAULT 1,
    hidden_at                 TEXT COLLATE "C",
    excluded_at               TEXT COLLATE "C",
    display_file_id           TEXT COLLATE "C",
    display_override_file_id  TEXT COLLATE "C",
    created_at                TEXT COLLATE "C" NOT NULL,
    updated_at                TEXT COLLATE "C" NOT NULL,
    -- The most recent explicit burst representative choice has the highest rank.
    representative_rank       BIGINT
);

CREATE TABLE {{schema}}.photo_files (
    source_provenance_identity TEXT COLLATE "C" REFERENCES {{schema}}.provenance(identity) DEFERRABLE INITIALLY DEFERRED,
    file_id              TEXT COLLATE "C" PRIMARY KEY,
    asset_id             TEXT COLLATE "C" REFERENCES {{schema}}.photo_assets(asset_id)
        ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    node_id              BIGINT NOT NULL UNIQUE REFERENCES {{schema}}.nodes(id)
        ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    role                 TEXT COLLATE "C" NOT NULL,
    sidecar_of_file_id   TEXT COLLATE "C",
    revision             BIGINT NOT NULL DEFAULT 1,
    rating               BIGINT NOT NULL DEFAULT 0,
    flag                 TEXT COLLATE "C" NOT NULL DEFAULT '',
    label                TEXT COLLATE "C" NOT NULL DEFAULT '',
    caption              TEXT COLLATE "C" NOT NULL DEFAULT '',
    creator              TEXT COLLATE "C" NOT NULL DEFAULT '',
    copyright            TEXT COLLATE "C" NOT NULL DEFAULT '',
    rotation             BIGINT NOT NULL DEFAULT 0,
    confirmed_fields     BIGINT NOT NULL DEFAULT 0,
    flag_owner           TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at           TEXT COLLATE "C" NOT NULL,
    FOREIGN KEY (sidecar_of_file_id) REFERENCES {{schema}}.photo_files(file_id)
        ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED
);

-- The date a Google Takeout .json file gave for a picture, keyed by its bytes.
CREATE TABLE {{schema}}.photo_sidecar_dates (
    blob_sha256  TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.blobs(hash) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    capture_time TEXT COLLATE "C" NOT NULL
);

ALTER TABLE {{schema}}.photo_assets ADD FOREIGN KEY (display_file_id) REFERENCES {{schema}}.photo_files(file_id)
        ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE {{schema}}.photo_assets ADD FOREIGN KEY (display_override_file_id) REFERENCES {{schema}}.photo_files(file_id)
        ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE {{schema}}.photo_sets (
    set_id TEXT COLLATE "C" PRIMARY KEY,
    name TEXT COLLATE "C" NOT NULL,
    starred BIGINT NOT NULL DEFAULT 0,
    revision BIGINT NOT NULL DEFAULT 1,
    cover_asset_id TEXT COLLATE "C" REFERENCES {{schema}}.photo_assets(asset_id) DEFERRABLE INITIALLY IMMEDIATE,
    created_at TEXT COLLATE "C" NOT NULL,
    updated_at TEXT COLLATE "C" NOT NULL,
    deleted_at TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.photo_change_receipts (
    face_version_id TEXT COLLATE "C",
    query_json TEXT COLLATE "C" NOT NULL DEFAULT '{}',
    receipt_order BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    receipt_id     TEXT COLLATE "C" PRIMARY KEY,
    operation      TEXT COLLATE "C" NOT NULL,
    asset_id       TEXT COLLATE "C",
    settings_key   TEXT COLLATE "C",
    set_id         TEXT COLLATE "C" REFERENCES {{schema}}.photo_sets(set_id) DEFERRABLE INITIALLY IMMEDIATE,
    before_revision BIGINT NOT NULL,
    after_revision BIGINT NOT NULL,
    before_json    TEXT COLLATE "C" NOT NULL,
    after_json     TEXT COLLATE "C" NOT NULL,
    created_at     TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.photo_library_settings (
    singleton       BIGINT PRIMARY KEY,
    preference      TEXT COLLATE "C",
    revision        BIGINT NOT NULL DEFAULT 1,
    updated_at      TEXT COLLATE "C" NOT NULL,
    burst_gap_seconds BIGINT,
    backup_interval_seconds BIGINT,
    backup_keep_last BIGINT,
    hidden_unlock_lifetime_seconds BIGINT,
    representative_sequence BIGINT
);

CREATE TABLE {{schema}}.photo_xmp_unsettled (asset_id TEXT COLLATE "C" PRIMARY KEY);

CREATE INDEX provenance_ingest ON {{schema}}.provenance(ingest_id, node_id);
CREATE INDEX provenance_node ON {{schema}}.provenance(node_id);

CREATE INDEX provenance_source_path ON {{schema}}.provenance(original_path);

CREATE UNIQUE INDEX provenance_direct_successor
    ON {{schema}}.provenance(supersedes) WHERE supersedes IS NOT NULL;

CREATE INDEX photo_technical_metadata_camera
    ON {{schema}}.photo_technical_metadata(camera_make_folded, camera_model_folded);

CREATE INDEX photo_technical_metadata_lens
    ON {{schema}}.photo_technical_metadata(lens_make_folded, lens_model_folded);

CREATE INDEX photo_technical_metadata_iso
    ON {{schema}}.photo_technical_metadata(iso);

CREATE INDEX photo_technical_metadata_location
    ON {{schema}}.photo_technical_metadata(latitude, longitude);

CREATE INDEX node_tags_tag_node ON {{schema}}.node_tags(tag_id, node_id);

CREATE INDEX node_supersessions_predecessor
    ON {{schema}}.node_supersessions(predecessor_node_id, successor_node_id);

CREATE INDEX photo_files_asset ON {{schema}}.photo_files(asset_id, role, file_id);

CREATE INDEX photo_assets_representative ON {{schema}}.photo_assets(representative_rank) WHERE representative_rank IS NOT NULL;

CREATE INDEX photo_files_sidecar ON {{schema}}.photo_files(sidecar_of_file_id);

CREATE INDEX photo_files_sidecar_nodes ON {{schema}}.photo_files(node_id) WHERE role='sidecar';

CREATE INDEX photo_change_receipts_asset
    ON {{schema}}.photo_change_receipts(asset_id, receipt_id);

CREATE INDEX photo_change_receipts_set ON {{schema}}.photo_change_receipts(set_id,receipt_id);

CREATE INDEX photo_change_receipts_operation ON {{schema}}.photo_change_receipts(operation,receipt_order);

CREATE INDEX photo_change_receipts_xmp_file
    ON {{schema}}.photo_change_receipts(((query_json::jsonb ->> 'file_id') COLLATE "C"))
    WHERE operation='xmp_sync';
CREATE INDEX photo_change_receipts_xmp_sidecar
    ON {{schema}}.photo_change_receipts(((query_json::jsonb #>> '{sync,sidecar,file_id}') COLLATE "C"))
    WHERE operation='xmp_sync';
CREATE INDEX photo_change_receipts_face_version
    ON {{schema}}.photo_change_receipts(face_version_id,receipt_id)
    WHERE operation='face_decision';

-- Keep the token byte-for-byte equal to SQLite, including 0/1 booleans and
-- member revisions ordered by numeric node ID. JSON extraction and ordered
-- aggregation are the only engine-specific expressions.
CREATE VIEW {{schema}}.photo_xmp_inputs AS
SELECT inputs.*, convert_to(token,'UTF8')<>COALESCE(saved_token,''::bytea) AS pending FROM (
 SELECT facts.*, token_base || occupied::integer || '|' || audit_active::integer AS token FROM (
 SELECT f.file_id,f.node_id,f.asset_id,xr.receipt_id,
 COALESCE((xr.query_json::jsonb ->> 'conflicts')::bigint,0) AS conflicts,
 decode(xr.query_json::jsonb ->> 'token','base64') AS saved_token,
 (f.role IN ('raw','image') AND n.trashed_at IS NULL AND (xr.receipt_id IS NOT NULL OR f.confirmed_fields<>0 OR EXISTS(SELECT 1 FROM {{schema}}.node_tags WHERE node_id=f.node_id) OR EXISTS(SELECT 1 FROM {{schema}}.photo_files sf WHERE sf.sidecar_of_file_id=f.file_id))) AS eligible,
 h.generation_id IS NOT NULL AS extracted,
 COALESCE(t.orientation,1) AS orientation,
 (SELECT count(*) FROM {{schema}}.photo_files WHERE asset_id=f.asset_id) AS members,
 EXISTS(SELECT 1 FROM {{schema}}.nodes o WHERE o.parent_id=n.parent_id AND o.name=n.name || '.xmp' AND o.trashed_at IS NULL) AS occupied,
 EXISTS(SELECT 1 FROM {{schema}}.audit_authority) AS audit_active,
 EXISTS(SELECT 1 FROM {{schema}}.audit_memberships WHERE node_id=f.node_id) AS audited,
 f.revision || '|' || f.role || '|' || a.asset_id || '|' || a.revision || '|' || n.revision || '|' || n.current_version_id || '|' ||
 (h.generation_id IS NOT NULL)::integer || ':' ||
 COALESCE(t.orientation,1) || '|' || (SELECT string_agg(
 n.id || ':' || n.revision || ':' || f.revision || ':' || COALESCE(f.sidecar_of_file_id,'') ||
 CASE WHEN EXISTS (SELECT 1 FROM {{schema}}.audit_memberships m WHERE m.node_id=n.id) THEN ':audited' ELSE '' END,
 ',' ORDER BY n.id)
 FROM {{schema}}.photo_files f JOIN {{schema}}.nodes n ON n.id=f.node_id
 WHERE f.asset_id=a.asset_id) || '|' AS token_base
 FROM {{schema}}.photo_files f JOIN {{schema}}.photo_assets a ON a.asset_id=f.asset_id JOIN {{schema}}.nodes n ON n.id=f.node_id
 LEFT JOIN {{schema}}.content_versions xv ON xv.version_id=n.current_version_id
 LEFT JOIN {{schema}}.source_metadata_heads h ON h.source_sha256=xv.blob_hash
 LEFT JOIN {{schema}}.photo_technical_metadata t ON t.generation_id=h.generation_id
 LEFT JOIN {{schema}}.photo_change_receipts xr ON xr.operation='xmp_sync' AND (xr.query_json::jsonb ->> 'file_id') COLLATE "C"=f.file_id
) facts
) inputs;

-- Retained metadata catalogs used by full enrollment validation.
CREATE TABLE {{schema}}.export_sources (
    id TEXT COLLATE "C" PRIMARY KEY,
    owner TEXT COLLATE "C" NOT NULL,
    request_sha256 TEXT COLLATE "C" NOT NULL,
    request_json BYTEA NOT NULL,
    canonical_json BYTEA NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    expires_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.export_chunks (
    source_id TEXT COLLATE "C" NOT NULL,
    chunk_index BIGINT NOT NULL,
    canonical_json BYTEA NOT NULL,
    PRIMARY KEY(source_id,chunk_index)
);

CREATE TABLE {{schema}}.export_members (
    source_id TEXT COLLATE "C" NOT NULL,
    node_id BIGINT NOT NULL,
    version_id TEXT COLLATE "C" NOT NULL,
    blob_hash TEXT COLLATE "C" NOT NULL,
    canonical_json BYTEA NOT NULL,
    PRIMARY KEY(source_id,node_id,version_id)
);

CREATE TABLE {{schema}}.export_plans (
    id TEXT COLLATE "C" PRIMARY KEY,
    owner TEXT COLLATE "C" NOT NULL,
    source_id TEXT COLLATE "C" NOT NULL,
    request_sha256 TEXT COLLATE "C" NOT NULL,
    canonical_json BYTEA NOT NULL,
    expires_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.export_documents (
    plan_id TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL,
    canonical_json BYTEA NOT NULL,
    PRIMARY KEY(plan_id,ordinal)
);

CREATE TABLE {{schema}}.export_role_roots (
    plan_id TEXT COLLATE "C" NOT NULL,
    blob_hash TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(plan_id,blob_hash)
);

CREATE TABLE {{schema}}.export_jobs (
    id TEXT COLLATE "C" PRIMARY KEY,
    owner TEXT COLLATE "C" NOT NULL,
    plan_id TEXT COLLATE "C" NOT NULL,
    request_sha256 TEXT COLLATE "C" NOT NULL,
    canonical_json BYTEA NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    epoch BIGINT NOT NULL,
    token TEXT COLLATE "C" NOT NULL,
    archive_name TEXT COLLATE "C" NOT NULL,
    expires_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.collection_snapshots (
    snapshot_id TEXT COLLATE "C" PRIMARY KEY,
    vault_uid UUID NOT NULL,
    predecessor_id TEXT COLLATE "C",
    source_collection_ids_json BYTEA NOT NULL DEFAULT '[]',
    member_count BIGINT NOT NULL,
    page_count BIGINT NOT NULL,
    member_hash TEXT COLLATE "C" NOT NULL,
    manifest_sha256 TEXT COLLATE "C" NOT NULL,
    canonical_json BYTEA NOT NULL,
    checksum TEXT COLLATE "C" NOT NULL,
    sealed_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.collection_snapshot_members (
    snapshot_id TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL,
    occurrence_id BYTEA NOT NULL,
    node_id BIGINT NOT NULL,
    content_version_id TEXT COLLATE "C" NOT NULL,
    blob_sha256 TEXT COLLATE "C" NOT NULL,
    size BIGINT NOT NULL,
    family_id BYTEA NOT NULL,
    parent_occurrence_id BYTEA,
    family_order BIGINT NOT NULL,
    display_name BYTEA NOT NULL,
    frozen_fields_json BYTEA NOT NULL,
    document_kind BYTEA NOT NULL,
    selected_source_pages_json BYTEA,
    selected_pdf_sha256 TEXT COLLATE "C",
    source_page_count BIGINT NOT NULL DEFAULT 0,
    source_collection_ids_json TEXT COLLATE "C" NOT NULL,
    canonical_json BYTEA NOT NULL,
    checksum TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (snapshot_id, ordinal),
    UNIQUE (snapshot_id, occurrence_id)
);

CREATE TABLE {{schema}}.collection_snapshot_representations (
    snapshot_id TEXT COLLATE "C" NOT NULL,
    occurrence_id BYTEA NOT NULL,
    role BYTEA NOT NULL,
    ordinal BIGINT NOT NULL,
    status TEXT COLLATE "C" NOT NULL,
    text_authority TEXT COLLATE "C" NOT NULL DEFAULT 'none',
    content_version_id TEXT COLLATE "C",
    blob_sha256 TEXT COLLATE "C",
    size BIGINT,
    media_type BYTEA NOT NULL,
    page_number BIGINT,
    verified_page_count BIGINT,
    rendition_build_id TEXT COLLATE "C",
    lexical_generation_id TEXT COLLATE "C",
    recipe_sha256 TEXT COLLATE "C",
    canonical_json BYTEA NOT NULL,
    checksum TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (snapshot_id, occurrence_id, role, ordinal)
);

CREATE TABLE {{schema}}.packages (
    package_id TEXT COLLATE "C" PRIMARY KEY,
    snapshot_id TEXT COLLATE "C",
    direction TEXT COLLATE "C" NOT NULL,
    package_name TEXT COLLATE "C" NOT NULL,
    party_label BYTEA NOT NULL,
    profile_sha256 TEXT COLLATE "C" NOT NULL,
    profile_json BYTEA NOT NULL,
    mapping_sha256 TEXT COLLATE "C" NOT NULL,
    mapping_json BYTEA NOT NULL,
    manifest_sha256 TEXT COLLATE "C" NOT NULL,
    manifest_blob_sha256 TEXT COLLATE "C" NOT NULL,
    predecessor_package_id TEXT COLLATE "C",
    relation BYTEA NOT NULL,
    ingest_id TEXT COLLATE "C",
    export_plan_id TEXT COLLATE "C",
    state TEXT COLLATE "C" NOT NULL,
    produced_on BYTEA,
    created_at TEXT COLLATE "C" NOT NULL,
    completed_at TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.package_volumes (
    package_id TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL,
    volume_name BYTEA NOT NULL,
    declared_root BYTEA NOT NULL,
    mapped_root BYTEA NOT NULL,
    resolved_root_sha256 TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (package_id, volume_name)
);

CREATE TABLE {{schema}}.bates_namespaces (
    namespace_id TEXT COLLATE "C" PRIMARY KEY,
    prefix TEXT COLLATE "C" NOT NULL,
    suffix TEXT COLLATE "C" NOT NULL,
    padding BIGINT NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    UNIQUE(prefix,suffix)
);

CREATE TABLE {{schema}}.bates_namespace_cursors (
    namespace_id TEXT COLLATE "C" PRIMARY KEY,
    next_sequence BIGINT NOT NULL
);

CREATE TABLE {{schema}}.bates_allocations (
    allocation_id TEXT COLLATE "C" PRIMARY KEY,
    operation_id TEXT COLLATE "C" NOT NULL UNIQUE,
    namespace_id TEXT COLLATE "C" NOT NULL,
    snapshot_id TEXT COLLATE "C" NOT NULL,
    request_sha256 TEXT COLLATE "C" NOT NULL,
    recipe_sha256 TEXT COLLATE "C" NOT NULL,
    start_sequence BIGINT NOT NULL,
    end_sequence BIGINT NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    committed_at TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.bates_page_labels (
    allocation_id TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL,
    namespace_id TEXT COLLATE "C" NOT NULL,
    sequence BIGINT NOT NULL,
    occurrence_id BYTEA NOT NULL,
    source_page BIGINT NOT NULL,
    output_page BIGINT NOT NULL,
    label TEXT COLLATE "C" NOT NULL UNIQUE,
    PRIMARY KEY(allocation_id,ordinal),
    UNIQUE(namespace_id,sequence)
);

CREATE TABLE {{schema}}.bates_artifacts (
    artifact_id TEXT COLLATE "C" PRIMARY KEY,
    allocation_id TEXT COLLATE "C" NOT NULL UNIQUE,
    blob_hash TEXT COLLATE "C" NOT NULL,
    size BIGINT NOT NULL,
    media_type TEXT COLLATE "C" NOT NULL,
    page_count BIGINT NOT NULL,
    recipe_json BYTEA NOT NULL,
    manifest_sha256 TEXT COLLATE "C" NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.bates_artifact_pages (
    artifact_id TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL,
    occurrence_id BYTEA NOT NULL,
    source_blob_sha256 TEXT COLLATE "C" NOT NULL,
    source_page BIGINT NOT NULL,
    output_page BIGINT NOT NULL,
    label TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(artifact_id,ordinal)
);

CREATE TABLE {{schema}}.package_records (
    package_id TEXT COLLATE "C" NOT NULL,
    row_id TEXT COLLATE "C" NOT NULL,
    load_file BYTEA NOT NULL,
    row_ordinal BIGINT NOT NULL,
    occurrence_id BYTEA NOT NULL,
    raw_json BYTEA NOT NULL,
    raw_sha256 TEXT COLLATE "C" NOT NULL,
    sensitive BIGINT NOT NULL,
    PRIMARY KEY (package_id, row_id),
    UNIQUE (package_id, occurrence_id)
);

CREATE TABLE {{schema}}.package_labels (
    package_id TEXT COLLATE "C" NOT NULL,
    provenance TEXT COLLATE "C" NOT NULL,
    label_set BYTEA NOT NULL,
    label BYTEA NOT NULL,
    occurrence_id BYTEA NOT NULL,
    content_version_id TEXT COLLATE "C" NOT NULL,
    artifact_id BYTEA,
    page_number BIGINT NOT NULL DEFAULT 0,
    page_state TEXT COLLATE "C" NOT NULL,
    endpoint TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (package_id, provenance, label_set, label, endpoint, occurrence_id, page_number)
);

CREATE TABLE {{schema}}.package_import_jobs (
    id TEXT COLLATE "C" PRIMARY KEY,
    owner BYTEA NOT NULL,
    operation_id TEXT COLLATE "C" NOT NULL,
    request_sha256 TEXT COLLATE "C" NOT NULL,
    preflight_id TEXT COLLATE "C" NOT NULL,
    package_id TEXT COLLATE "C" NOT NULL,
    claim_owner BYTEA,
    lease_expires_at TEXT COLLATE "C",
    state TEXT COLLATE "C" NOT NULL,
    epoch BIGINT NOT NULL,
    token TEXT COLLATE "C" NOT NULL,
    job_json BYTEA NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    updated_at TEXT COLLATE "C" NOT NULL,
    failure_code TEXT COLLATE "C" NOT NULL DEFAULT '',
    UNIQUE(owner, operation_id),
    UNIQUE(package_id)
);

CREATE TABLE {{schema}}.package_import_receipts (
    query_json TEXT COLLATE "C" NOT NULL,
    receipt_id TEXT COLLATE "C" PRIMARY KEY,
    package_id TEXT COLLATE "C" NOT NULL,
    record_key TEXT COLLATE "C" NOT NULL,
    occurrence_id BYTEA NOT NULL,
    content_version_id TEXT COLLATE "C",
    state TEXT COLLATE "C" NOT NULL,
    receipt_json BYTEA NOT NULL,
    recorded_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.page_documents (
    version_id TEXT COLLATE "C" PRIMARY KEY,
    canonical_json BYTEA NOT NULL,
    checksum TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.page_frames (
    version_id TEXT COLLATE "C" NOT NULL,
    page BIGINT NOT NULL,
    canonical_json BYTEA NOT NULL,
    checksum TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(version_id,page)
);

CREATE TABLE {{schema}}.page_recipes (
    checksum TEXT COLLATE "C" PRIMARY KEY,
    canonical_json BYTEA NOT NULL
);

CREATE TABLE {{schema}}.page_images (
    version_id TEXT COLLATE "C" NOT NULL,
    page BIGINT NOT NULL,
    recipe_sha256 TEXT COLLATE "C" NOT NULL,
    canonical_json BYTEA NOT NULL,
    checksum TEXT COLLATE "C" NOT NULL,
    blob_hash TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(version_id,recipe_sha256,page)
);

CREATE TABLE {{schema}}.page_render_jobs (
    id TEXT COLLATE "C" PRIMARY KEY,
    node_id BIGINT NOT NULL,
    version_id TEXT COLLATE "C" NOT NULL,
    request_sha256 TEXT COLLATE "C" NOT NULL,
    request_json BYTEA NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    results_json BYTEA NOT NULL,
    failure_code TEXT COLLATE "C" NOT NULL,
    epoch BIGINT NOT NULL,
    token TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    updated_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.package_preflights (
    preflight_id TEXT COLLATE "C" PRIMARY KEY,
    owner BYTEA NOT NULL,
    source_kind TEXT COLLATE "C" NOT NULL,
    source_ref BYTEA NOT NULL,
    source_locator BYTEA NOT NULL DEFAULT '',
    profile_sha256 TEXT COLLATE "C" NOT NULL,
    profile_json TEXT COLLATE "C" NOT NULL DEFAULT '',
    mapping_sha256 TEXT COLLATE "C" NOT NULL,
    mapping_json TEXT COLLATE "C" NOT NULL DEFAULT '',
    manifest_sha256 TEXT COLLATE "C" NOT NULL,
    manifest_blob_sha256 TEXT COLLATE "C" NOT NULL,
    diagnostics_blob_sha256 TEXT COLLATE "C",
    canonical_json BYTEA NOT NULL,
    diagnostics_json BYTEA NOT NULL,
    blocking BIGINT NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    expires_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.blob_stores (
    store_id        TEXT COLLATE "C" PRIMARY KEY,
    name            TEXT COLLATE "C" NOT NULL UNIQUE,
    kind            TEXT COLLATE "C" NOT NULL,
    role            TEXT COLLATE "C" NOT NULL,
    lifecycle       TEXT COLLATE "C" NOT NULL,
    binding         TEXT COLLATE "C" NOT NULL,
    ownership_epoch TEXT COLLATE "C" NOT NULL,
    created_at      TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.storage_operations (
    operation_id      TEXT COLLATE "C" PRIMARY KEY,
    kind              TEXT COLLATE "C" NOT NULL,
    source_store_id   TEXT COLLATE "C",
    request_version   BIGINT NOT NULL,
    request_digest    TEXT COLLATE "C" NOT NULL,
    request_json      TEXT COLLATE "C" NOT NULL,
    plan_json         TEXT COLLATE "C" NOT NULL,
    state             TEXT COLLATE "C" NOT NULL,
    cursor            TEXT COLLATE "C" NOT NULL DEFAULT '',
    total_objects     BIGINT NOT NULL DEFAULT 0,
    completed_objects BIGINT NOT NULL DEFAULT 0,
    copied_objects    BIGINT NOT NULL DEFAULT 0,
    copied_bytes      BIGINT NOT NULL DEFAULT 0,
    cancel_requested  BIGINT NOT NULL DEFAULT 0,
    error             TEXT COLLATE "C" NOT NULL DEFAULT '',
    receipt_json      TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at        TEXT COLLATE "C" NOT NULL,
    updated_at        TEXT COLLATE "C" NOT NULL,
    finished_at       TEXT COLLATE "C",
    retention_until   TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.media_sources (
    source_id       BYTEA PRIMARY KEY,
    kind            TEXT COLLATE "C" NOT NULL,
    provider        BYTEA NOT NULL,
    origin_scope    BYTEA NOT NULL,
    identity_sha256 TEXT COLLATE "C" NOT NULL UNIQUE,
    created_at      TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.media_source_versions (
    source_version_id  BYTEA PRIMARY KEY,
    source_id          BYTEA NOT NULL,
    revision           BIGINT NOT NULL,
    content_version_id TEXT COLLATE "C" NOT NULL,
    capture_json       TEXT COLLATE "C" NOT NULL,
    created_at         TEXT COLLATE "C" NOT NULL,
    UNIQUE (source_id, revision)
);

CREATE TABLE {{schema}}.media_occurrences (
    occurrence_id         BYTEA PRIMARY KEY,
    source_id             BYTEA NOT NULL,
    source_version_id     BYTEA,
    caller_principal      BYTEA NOT NULL,
    caller_occurrence_ref BYTEA NOT NULL,
    caller_revision       BYTEA NOT NULL,
    caller_filename       BYTEA NOT NULL,
    caller_person_ref     BYTEA NOT NULL,
    speaker_label         BYTEA NOT NULL,
    message_json          TEXT COLLATE "C" NOT NULL,
    visible               BIGINT NOT NULL,
    first_seen_at         TEXT COLLATE "C" NOT NULL,
    revoked_at            TEXT COLLATE "C",
    UNIQUE (caller_principal, caller_occurrence_ref, caller_revision)
);

CREATE TABLE {{schema}}.media_input_artifacts (
    input_binding_json TEXT COLLATE "C" NOT NULL,
    input_id           BYTEA PRIMARY KEY,
    occurrence_id      BYTEA NOT NULL,
    source_id          BYTEA NOT NULL,
    source_version_id  BYTEA,
    content_version_id TEXT COLLATE "C" NOT NULL,
    kind               TEXT COLLATE "C" NOT NULL,
    origin             BYTEA NOT NULL,
    provider           BYTEA NOT NULL,
    language           BYTEA NOT NULL,
    input_sha256       TEXT COLLATE "C" NOT NULL,
    created_at         TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.media_operations (
    receipt_source_version_id BYTEA NOT NULL DEFAULT '',
    receipt_operation_state BYTEA NOT NULL DEFAULT '',
    operation_id  TEXT COLLATE "C" PRIMARY KEY,
    principal     BYTEA NOT NULL,
    verb          TEXT COLLATE "C" NOT NULL,
    request_sha256 TEXT COLLATE "C" NOT NULL,
    source_id     BYTEA,
    receipt_json  TEXT COLLATE "C" NOT NULL,
    created_at    TEXT COLLATE "C" NOT NULL,
    updated_at    TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.visual_preview_generations (
    generation_id         TEXT COLLATE "C" PRIMARY KEY,
    vault_uid UUID NOT NULL,
    content_version_id    TEXT COLLATE "C" NOT NULL,
    source_sha256         TEXT COLLATE "C" NOT NULL,
    contract_version      TEXT COLLATE "C" NOT NULL,
    recipe_fingerprint    TEXT COLLATE "C" NOT NULL,
    canonical_result      BYTEA NOT NULL,
    checksum              TEXT COLLATE "C" NOT NULL,
    state                 TEXT COLLATE "C" NOT NULL,
    output_blob_hash      TEXT COLLATE "C",
    output_size           BIGINT,
    output_media_type     TEXT COLLATE "C",
    output_width          BIGINT,
    output_height         BIGINT,
    failure_code          TEXT COLLATE "C",
    failure_detail BYTEA,
    created_at            TEXT COLLATE "C" NOT NULL,
    UNIQUE (content_version_id, recipe_fingerprint),
    UNIQUE (content_version_id, generation_id)
);

CREATE TABLE {{schema}}.visual_preview_heads (
    content_version_id TEXT COLLATE "C" PRIMARY KEY,
    generation_id      TEXT COLLATE "C" NOT NULL UNIQUE,
    published_at       TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.collection_labels (
    ingest_id  TEXT COLLATE "C" PRIMARY KEY,
    label      TEXT COLLATE "C" UNIQUE,
    revision   BIGINT NOT NULL,
    updated_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.watch_sources (
    watch_name BYTEA NOT NULL,
    source_ref BYTEA NOT NULL,
    node_id    BIGINT NOT NULL UNIQUE,
    blob_hash  TEXT COLLATE "C" NOT NULL,
    size       BIGINT NOT NULL,
    pending_version_id TEXT COLLATE "C",
    PRIMARY KEY (watch_name, source_ref)
);

CREATE TABLE {{schema}}.watch_source_absences (
    watch_name BYTEA NOT NULL,
    source_ref BYTEA NOT NULL,
    absent_since TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (watch_name, source_ref),
    FOREIGN KEY (watch_name, source_ref)
        REFERENCES {{schema}}.watch_sources(watch_name, source_ref)
        ON UPDATE CASCADE ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE {{schema}}.push_sources (
    push_name          TEXT COLLATE "C" NOT NULL,
    source_ref         TEXT COLLATE "C" NOT NULL,
    node_id            BIGINT NOT NULL UNIQUE,
    provenance_identity TEXT COLLATE "C" NOT NULL UNIQUE,
    blob_hash          TEXT COLLATE "C" NOT NULL,
    size               BIGINT NOT NULL,
    accepted_at        TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (push_name, source_ref)
);

CREATE TABLE {{schema}}.processing_incarnations (
    incarnation_id TEXT COLLATE "C" PRIMARY KEY,
    created_at     TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.current_processing_incarnation (
    singleton      BIGINT PRIMARY KEY,
    incarnation_id TEXT COLLATE "C" NOT NULL UNIQUE
);

CREATE TABLE {{schema}}.processing_consent_grants (
    grant_id                  TEXT COLLATE "C" PRIMARY KEY,
    consent_set_id            TEXT COLLATE "C" NOT NULL,
    vault_uid UUID NOT NULL,
    incarnation_id            TEXT COLLATE "C" NOT NULL,
    principal BYTEA NOT NULL,
    scope BYTEA NOT NULL,
    profile_fingerprint       TEXT COLLATE "C" NOT NULL,
    disclosure_fingerprint    TEXT COLLATE "C" NOT NULL,
    input_classes_json        TEXT COLLATE "C" NOT NULL,
    retained_classes_json     TEXT COLLATE "C" NOT NULL,
    revocation_fence          BIGINT NOT NULL,
    issued_at                 TEXT COLLATE "C" NOT NULL,
    expires_at                TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.processing_consent_revocations (
    revocation_id  TEXT COLLATE "C" PRIMARY KEY,
    vault_uid UUID NOT NULL,
    incarnation_id TEXT COLLATE "C" NOT NULL,
    principal BYTEA NOT NULL,
    scope BYTEA NOT NULL,
    fence          BIGINT NOT NULL,
    revoked_at     TEXT COLLATE "C" NOT NULL,
    UNIQUE (vault_uid, incarnation_id, principal, scope, fence)
);

CREATE TABLE {{schema}}.processing_profiles (
    profile_fingerprint               TEXT COLLATE "C" PRIMARY KEY,
    canonical_profile                 TEXT COLLATE "C" NOT NULL,
    embedding_bindings_json TEXT COLLATE "C" NOT NULL,
    rendition_request_fingerprint     TEXT COLLATE "C" NOT NULL,
    evidence_lexical_fingerprint      TEXT COLLATE "C" NOT NULL,
    retention_disclosure_fingerprint  TEXT COLLATE "C" NOT NULL,
    attachment_policy_fingerprint     TEXT COLLATE "C" NOT NULL,
    consent_fingerprint               TEXT COLLATE "C" NOT NULL,
    rendition_disclosure_fingerprint  TEXT COLLATE "C" NOT NULL,
    trust_boundary BYTEA NOT NULL
);

CREATE TABLE {{schema}}.rendition_builds (
    build_id                             TEXT COLLATE "C" PRIMARY KEY,
    vault_uid UUID NOT NULL,
    source_sha256                        TEXT COLLATE "C" NOT NULL,
    rendition_request_fingerprint        TEXT COLLATE "C" NOT NULL,
    evidence_lexical_fingerprint         TEXT COLLATE "C" NOT NULL,
    captured_artifact_policy_fingerprint TEXT COLLATE "C" NOT NULL,
    captured_artifact_policy_json        TEXT COLLATE "C" NOT NULL,
    authorization_checksum               TEXT COLLATE "C" NOT NULL,
    provider_operation_id BYTEA NOT NULL,
    provider_receipt_json                 TEXT COLLATE "C" NOT NULL,
    evidence_checksum                    TEXT COLLATE "C" NOT NULL,
    rendition_checksum                   TEXT COLLATE "C" NOT NULL,
    markdown_checksum                    TEXT COLLATE "C" NOT NULL,
    completeness                         TEXT COLLATE "C" NOT NULL,
    partial_success                      BIGINT NOT NULL,
    truncated                            BIGINT NOT NULL,
    warnings_json                        TEXT COLLATE "C" NOT NULL,
    completed_at                         TEXT COLLATE "C" NOT NULL,
    declared_artifact_count              BIGINT NOT NULL,
    unit_count                           BIGINT NOT NULL,
    lexical_segment_count                BIGINT NOT NULL,
    UNIQUE (vault_uid, build_id)
);

CREATE TABLE {{schema}}.rendition_artifacts (
    build_id    TEXT COLLATE "C" NOT NULL,
    artifact_id BYTEA NOT NULL,
    role        TEXT COLLATE "C" NOT NULL,
    blob_hash   TEXT COLLATE "C" NOT NULL,
    size        BIGINT NOT NULL,
    checksum    TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (build_id, artifact_id)
);

CREATE TABLE {{schema}}.rendition_units (
    build_id          TEXT COLLATE "C" NOT NULL,
    unit_id BYTEA NOT NULL,
    evidence_unit_id BYTEA NOT NULL,
    unit_order        BIGINT NOT NULL,
    checksum          TEXT COLLATE "C" NOT NULL,
    heading_path_json TEXT COLLATE "C" NOT NULL,
    locator_json      TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (build_id, unit_id),
    UNIQUE (build_id, unit_order)
);

CREATE TABLE {{schema}}.rendition_lexical_segments (
    build_id     TEXT COLLATE "C" NOT NULL,
    segment_id BYTEA NOT NULL,
    unit_id BYTEA NOT NULL,
    segment_order BIGINT NOT NULL,
    char_start   BIGINT NOT NULL,
    char_end     BIGINT NOT NULL,
    checksum     TEXT COLLATE "C" NOT NULL,
    text         BYTEA NOT NULL,
    PRIMARY KEY (build_id, segment_id),
    UNIQUE (build_id, segment_order)
);

CREATE TABLE {{schema}}.rendition_attachments (
    attachment_id                    TEXT COLLATE "C" PRIMARY KEY,
    vault_uid UUID NOT NULL,
    content_version_id               TEXT COLLATE "C" NOT NULL,
    build_id                          TEXT COLLATE "C" NOT NULL,
    profile_fingerprint               TEXT COLLATE "C" NOT NULL,
    retention_disclosure_fingerprint  TEXT COLLATE "C" NOT NULL,
    attachment_policy_fingerprint     TEXT COLLATE "C" NOT NULL,
    consent_fingerprint               TEXT COLLATE "C" NOT NULL,
    rendition_disclosure_fingerprint  TEXT COLLATE "C" NOT NULL,
    trust_boundary BYTEA NOT NULL,
    attached_at                       TEXT COLLATE "C" NOT NULL,
    UNIQUE (content_version_id, profile_fingerprint, attachment_id),
    UNIQUE (content_version_id, profile_fingerprint, build_id)
);

CREATE TABLE {{schema}}.rendition_heads (
    content_version_id          TEXT COLLATE "C" NOT NULL,
    profile_fingerprint         TEXT COLLATE "C" NOT NULL,
    attachment_id               TEXT COLLATE "C" NOT NULL,
    published_at                TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (content_version_id, profile_fingerprint)
);

CREATE TABLE {{schema}}.embedding_vector_spaces (
    vector_space_id          TEXT COLLATE "C" PRIMARY KEY,
    contract_version         TEXT COLLATE "C" NOT NULL,
    descriptor_json          BYTEA NOT NULL,
    provider_descriptor BYTEA NOT NULL,
    provider_revision BYTEA NOT NULL,
    descriptor_fingerprint   TEXT COLLATE "C" NOT NULL,
    compatibility_id BYTEA NOT NULL,
    dimensions               BIGINT NOT NULL,
    metric                   TEXT COLLATE "C" NOT NULL,
    normalization            TEXT COLLATE "C" NOT NULL,
    scalar_encoding          TEXT COLLATE "C" NOT NULL,
    document_formatter BYTEA NOT NULL,
    query_formatter BYTEA NOT NULL,
    model_input_fingerprint  TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.embedding_input_generations (
    generation_id                  TEXT COLLATE "C" PRIMARY KEY,
    generation_blob_hash           TEXT COLLATE "C",
    generation_encoded_size        BIGINT NOT NULL,
    generation_checksum            TEXT COLLATE "C" NOT NULL,
    source_version_id              TEXT COLLATE "C" NOT NULL,
    profile_fingerprint            TEXT COLLATE "C" NOT NULL,
    evidence_fingerprint           TEXT COLLATE "C" NOT NULL,
    tokenizer_fingerprint          TEXT COLLATE "C" NOT NULL,
    chunk_policy_fingerprint       TEXT COLLATE "C" NOT NULL,
    formatter_fingerprint          TEXT COLLATE "C" NOT NULL,
    attachment_context_fingerprint TEXT COLLATE "C" NOT NULL,
    attachment_id                  TEXT COLLATE "C",
    input_count                    BIGINT NOT NULL,
    created_at                     TEXT COLLATE "C" NOT NULL,
    admission_origin               TEXT COLLATE "C" NOT NULL DEFAULT ''
);

CREATE TABLE {{schema}}.embedding_jobs (
    job_id              TEXT COLLATE "C" PRIMARY KEY,
    vault_uid UUID NOT NULL,
    content_version_id  TEXT COLLATE "C" NOT NULL,
    profile_fingerprint TEXT COLLATE "C" NOT NULL,
    binding_id          TEXT COLLATE "C" NOT NULL,
    input_kind          TEXT COLLATE "C" NOT NULL,
    generation_id       TEXT COLLATE "C" NOT NULL,
    vector_space_id     TEXT COLLATE "C" NOT NULL,
    principal BYTEA NOT NULL,
    scope BYTEA NOT NULL,
    authorization_grant_id TEXT COLLATE "C" NOT NULL,
    authorization_incarnation_id TEXT COLLATE "C" NOT NULL,
    authorization_revocation_fence BIGINT NOT NULL,
    state               TEXT COLLATE "C" NOT NULL,
    claim_owner BYTEA,
    claim_epoch         BIGINT NOT NULL DEFAULT 0,
    claim_count         BIGINT NOT NULL DEFAULT 0,
    lease_expires_at    TEXT COLLATE "C",
    available_at        TEXT COLLATE "C" NOT NULL,
    failure_code        TEXT COLLATE "C",
    receipt_json        TEXT COLLATE "C",
    created_at          TEXT COLLATE "C" NOT NULL,
    updated_at          TEXT COLLATE "C" NOT NULL,
    UNIQUE (content_version_id,profile_fingerprint,binding_id,input_kind,generation_id,
            authorization_grant_id,authorization_incarnation_id,authorization_revocation_fence)
);

CREATE TABLE {{schema}}.embedding_generation_inputs (
    generation_id     TEXT COLLATE "C" NOT NULL,
    input_id BYTEA NOT NULL,
    input_order       BIGINT NOT NULL,
    rendered_checksum TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (generation_id, input_id),
    UNIQUE (generation_id, input_order)
);

CREATE INDEX embedding_generation_inputs_checksum ON {{schema}}.embedding_generation_inputs(rendered_checksum, input_order, generation_id);

CREATE TABLE {{schema}}.embedding_explicit_requests (
    generation_id TEXT COLLATE "C" NOT NULL,
    binding_id    TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (generation_id, binding_id)
);

CREATE TABLE {{schema}}.embedding_vector_sets (
    vector_set_id      TEXT COLLATE "C" PRIMARY KEY,
    contract_version   TEXT COLLATE "C" NOT NULL,
    vector_space_id    TEXT COLLATE "C" NOT NULL,
    payload_blob_hash  TEXT COLLATE "C" NOT NULL,
    payload_size       BIGINT NOT NULL,
    payload_checksum   TEXT COLLATE "C" NOT NULL,
    manifest_checksum  TEXT COLLATE "C" NOT NULL,
    row_count          BIGINT NOT NULL,
    dimensions         BIGINT NOT NULL
);

CREATE TABLE {{schema}}.embedding_vector_rows (
    vector_set_id  TEXT COLLATE "C" NOT NULL,
    row_id BYTEA NOT NULL,
    row_order      BIGINT NOT NULL,
    input_id BYTEA NOT NULL,
    dimensions     BIGINT NOT NULL,
    checksum       TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (vector_set_id, row_id),
    UNIQUE (vector_set_id, row_order),
    UNIQUE (vector_set_id, input_id)
);

CREATE TABLE {{schema}}.embedding_sets (
    embedding_set_id             TEXT COLLATE "C" PRIMARY KEY,
    vault_uid UUID NOT NULL,
    binding_id                   TEXT COLLATE "C" NOT NULL,
    input_kind                   TEXT COLLATE "C" NOT NULL,
    content_version_id           TEXT COLLATE "C" NOT NULL,
    profile_fingerprint          TEXT COLLATE "C" NOT NULL,
    embedding_input_fingerprint  TEXT COLLATE "C" NOT NULL,
    vector_space_id              TEXT COLLATE "C" NOT NULL,
    input_generation_id          TEXT COLLATE "C" NOT NULL,
    vector_set_id                TEXT COLLATE "C" NOT NULL,
    created_at                   TEXT COLLATE "C" NOT NULL,
    UNIQUE (vault_uid, content_version_id, binding_id, input_kind,
            vector_space_id, input_generation_id, vector_set_id)
);

CREATE TABLE {{schema}}.embedding_heads (
    content_version_id   TEXT COLLATE "C" NOT NULL,
    binding_id           TEXT COLLATE "C" NOT NULL,
    input_kind           TEXT COLLATE "C" NOT NULL,
    embedding_set_id     TEXT COLLATE "C" NOT NULL,
    vector_space_id      TEXT COLLATE "C" NOT NULL,
    profile_fingerprint  TEXT COLLATE "C" NOT NULL,
    published_at         TEXT COLLATE "C" NOT NULL,
    fencing_token        BIGINT NOT NULL,
    PRIMARY KEY (content_version_id, profile_fingerprint, binding_id, input_kind)
);

CREATE TABLE {{schema}}.embedding_failures (
    content_version_id   TEXT COLLATE "C" NOT NULL,
    profile_fingerprint  TEXT COLLATE "C" NOT NULL,
    binding_id           TEXT COLLATE "C" NOT NULL,
    input_kind           TEXT COLLATE "C" NOT NULL,
    failure_code         TEXT COLLATE "C" NOT NULL,
    failed_at            TEXT COLLATE "C" NOT NULL,
    fencing_token        BIGINT NOT NULL,
    attachment_id        TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (content_version_id, profile_fingerprint, binding_id, input_kind)
);

CREATE TABLE {{schema}}.rendition_lexical_index (
    row_id     BIGINT PRIMARY KEY,
    build_id   TEXT COLLATE "C" NOT NULL,
    segment_id BYTEA NOT NULL,
    text       BYTEA NOT NULL,
    search_text TEXT COLLATE "C" NOT NULL DEFAULT '',
    search_vector TSVECTOR GENERATED ALWAYS AS ({{schema}}.lexical_vector(search_text)) STORED,
    UNIQUE (build_id, segment_id)
);

CREATE TABLE {{schema}}.rendition_lexical_generations (
    generation_id TEXT COLLATE "C" PRIMARY KEY,
    stream_id     TEXT COLLATE "C" NOT NULL,
    segment_count BIGINT NOT NULL,
    build_count   BIGINT NOT NULL,
    built_at      TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.rendition_lexical_generation_manifests (
    generation_id  TEXT COLLATE "C" PRIMARY KEY,
    manifest_digest TEXT COLLATE "C" NOT NULL
);

CREATE INDEX rendition_lexical_generations_stream
    ON {{schema}}.rendition_lexical_generations(stream_id);

CREATE TABLE {{schema}}.rendition_lexical_stream_builds (
    stream_id      TEXT COLLATE "C" NOT NULL,
    ordinal        BIGINT NOT NULL,
    build_id       TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.rendition_builds(build_id) DEFERRABLE INITIALLY IMMEDIATE,
    PRIMARY KEY (stream_id, ordinal),
    UNIQUE (stream_id, build_id)
);

CREATE INDEX rendition_lexical_stream_builds_build
    ON {{schema}}.rendition_lexical_stream_builds(build_id);

CREATE VIEW {{schema}}.rendition_lexical_generation_builds(generation_id, build_id) AS
    SELECT g.generation_id, b.build_id
    FROM {{schema}}.rendition_lexical_generations g
    JOIN {{schema}}.rendition_lexical_stream_builds b
      ON b.stream_id=g.stream_id AND b.ordinal<=g.build_count;

CREATE TABLE {{schema}}.rendition_lexical_heads (
    singleton     BIGINT PRIMARY KEY,
    generation_id TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.rendition_lexical_superseded (
    generation_id TEXT COLLATE "C" PRIMARY KEY
);

CREATE TABLE {{schema}}.rendition_jobs (
    job_id                               TEXT COLLATE "C" PRIMARY KEY,
    vault_uid UUID NOT NULL,
    source_sha256                        TEXT COLLATE "C" NOT NULL,
    rendition_request_fingerprint        TEXT COLLATE "C" NOT NULL,
    evidence_lexical_fingerprint         TEXT COLLATE "C" NOT NULL,
    captured_artifact_policy_fingerprint TEXT COLLATE "C" NOT NULL,
    execution_identity_fingerprint        TEXT COLLATE "C" NOT NULL,
    execution_identity_json               TEXT COLLATE "C" NOT NULL,
    execution_snapshot_json               TEXT COLLATE "C",
    captured_artifact_policy_json        TEXT COLLATE "C" NOT NULL,
    state                                TEXT COLLATE "C" NOT NULL,
    phase                                TEXT COLLATE "C" NOT NULL,
    claim_owner BYTEA,
    claim_epoch                          BIGINT NOT NULL DEFAULT 0,
    lease_expires_at                     TEXT COLLATE "C",
    available_at                         TEXT COLLATE "C" NOT NULL,
    provider_started                     BIGINT NOT NULL DEFAULT 0,
    provider_attempts                    BIGINT NOT NULL DEFAULT 0,
    provider_resume_handle               TEXT COLLATE "C",
    selected_waiter_id                   TEXT COLLATE "C",
    authorization_grant_id               TEXT COLLATE "C",
    authorization_incarnation_id         TEXT COLLATE "C",
    authorization_revocation_fence       BIGINT,
    lexical_generation_id                TEXT COLLATE "C",
    failure_code                         TEXT COLLATE "C",
    created_at                           TEXT COLLATE "C" NOT NULL,
    updated_at                           TEXT COLLATE "C" NOT NULL,
    failure_characters BIGINT,
    failure_character_limit BIGINT
);

CREATE TABLE {{schema}}.rendition_job_waiters (
    waiter_id                TEXT COLLATE "C" PRIMARY KEY,
    job_id                   TEXT COLLATE "C" NOT NULL,
    content_version_id       TEXT COLLATE "C" NOT NULL,
    profile_fingerprint      TEXT COLLATE "C" NOT NULL,
    principal BYTEA NOT NULL,
    scope BYTEA NOT NULL,
    disclosure_fingerprint   TEXT COLLATE "C" NOT NULL,
    input_classes_json       TEXT COLLATE "C" NOT NULL,
    retained_classes_json    TEXT COLLATE "C" NOT NULL,
    authorization_grant_id   TEXT COLLATE "C" NOT NULL,
    authorization_incarnation_id TEXT COLLATE "C" NOT NULL,
    authorization_revocation_fence BIGINT NOT NULL,
    state                    TEXT COLLATE "C" NOT NULL,
    failure_code             TEXT COLLATE "C",
    attachment_id            TEXT COLLATE "C" NOT NULL,
    created_at               TEXT COLLATE "C" NOT NULL,
    updated_at               TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.current_rendition_roots (
    root_id BYTEA PRIMARY KEY,
    root_kind     TEXT COLLATE "C" NOT NULL,
    target_kind   TEXT COLLATE "C" NOT NULL,
    target_id     TEXT COLLATE "C" NOT NULL,
    fencing_token BIGINT NOT NULL,
    recorded_at   TEXT COLLATE "C" NOT NULL,
    expires_at    TEXT COLLATE "C",
    active        BIGINT NOT NULL,
    released_at   TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.batch_tag_receipts (
    operation_id  TEXT COLLATE "C" PRIMARY KEY,
    request_digest TEXT COLLATE "C" NOT NULL,
    receipt_json  BYTEA NOT NULL
);

CREATE TABLE {{schema}}.saved_queries (
    photo_scope BIGINT NOT NULL,
    id          TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    name        TEXT COLLATE "C" NOT NULL UNIQUE,
    description TEXT COLLATE "C" NOT NULL,
    kind        TEXT COLLATE "C" NOT NULL,
    payload     BYTEA NOT NULL,
    fingerprint TEXT COLLATE "C" NOT NULL,
    revision    BIGINT NOT NULL DEFAULT 1,
    created_at  TEXT COLLATE "C" NOT NULL,
    updated_at  TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.saved_query_runs (
    run_id                     TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    saved_query_id             TEXT COLLATE "C" NOT NULL,
    saved_query_revision       BIGINT NOT NULL,
    query_fingerprint          TEXT COLLATE "C" NOT NULL,
    snapshot_id                TEXT COLLATE "C" NOT NULL,
    member_hash                TEXT COLLATE "C" NOT NULL,
    total                      BIGINT NOT NULL,
    total_bytes                BIGINT NOT NULL,
    ran_at                     TEXT COLLATE "C" NOT NULL,
    expires_at                 TEXT COLLATE "C" NOT NULL,
    previous_run_id            TEXT COLLATE "C",
    previous_member_hash       TEXT COLLATE "C",
    previous_total             BIGINT,
    previous_query_fingerprint TEXT COLLATE "C",
    photos                     BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX saved_query_runs_definition ON {{schema}}.saved_query_runs(saved_query_id, ran_at DESC);

CREATE TABLE {{schema}}.term_report_history (
    id           TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    parent_id    TEXT COLLATE "C" NOT NULL,
    observed_at  TEXT COLLATE "C" NOT NULL,
    request_json BYTEA NOT NULL,
    summary_json BYTEA NOT NULL
);

CREATE TABLE {{schema}}.extracted_text (
    id                BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    blob_hash         TEXT COLLATE "C" NOT NULL,
    extractor         BYTEA NOT NULL,
    extractor_version BIGINT NOT NULL,
    status            TEXT COLLATE "C" NOT NULL,
    error             BYTEA,
    attempts          BIGINT NOT NULL DEFAULT 0,
    text              BYTEA,
    search_text TEXT COLLATE "C" NOT NULL DEFAULT '',
    search_vector TSVECTOR GENERATED ALWAYS AS ({{schema}}.lexical_vector(search_text)) STORED,
    extracted_at      TEXT COLLATE "C" NOT NULL,
    UNIQUE (blob_hash, extractor)
);

CREATE TABLE {{schema}}.email_generations (
    generation_id TEXT COLLATE "C" PRIMARY KEY,
    source_sha256 TEXT COLLATE "C" NOT NULL,
    source_size BIGINT NOT NULL,
    recipe_fingerprint TEXT COLLATE "C" NOT NULL,
    canonical_json BYTEA NOT NULL,
    checksum TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    UNIQUE (source_sha256, source_size, recipe_fingerprint)
);

CREATE TABLE {{schema}}.email_part_artifacts (
    generation_id TEXT COLLATE "C" NOT NULL,
    part_path TEXT COLLATE "C" NOT NULL,
    role TEXT COLLATE "C" NOT NULL,
    blob_hash TEXT COLLATE "C" NOT NULL,
    size BIGINT NOT NULL,
    PRIMARY KEY (generation_id, part_path, role)
);

CREATE TABLE {{schema}}.email_attachments (
    attachment_id TEXT COLLATE "C" PRIMARY KEY,
    content_version_id TEXT COLLATE "C" NOT NULL,
    generation_id TEXT COLLATE "C" NOT NULL,
    attached_at TEXT COLLATE "C" NOT NULL,
    UNIQUE (content_version_id, generation_id),
    UNIQUE (content_version_id, attachment_id)
);

CREATE TABLE {{schema}}.email_heads (
    content_version_id TEXT COLLATE "C" PRIMARY KEY,
    attachment_id TEXT COLLATE "C" NOT NULL,
    published_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.email_body_results (
    email_attachment_id TEXT COLLATE "C" PRIMARY KEY,
    body_recipe_fingerprint TEXT COLLATE "C" NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    part_path TEXT COLLATE "C",
    rendition_attachment_id TEXT COLLATE "C",
    reason TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.email_document_publications (
    operation_id TEXT COLLATE "C" PRIMARY KEY,
    request_digest TEXT COLLATE "C" NOT NULL,
    parent_version_id TEXT COLLATE "C" NOT NULL,
    email_attachment_id TEXT COLLATE "C" NOT NULL,
    request_json TEXT COLLATE "C" NOT NULL,
    receipt_json TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.email_document_relations (
    operation_id TEXT COLLATE "C" NOT NULL,
    occurrence_order BIGINT NOT NULL,
    child_version_id TEXT COLLATE "C",
    PRIMARY KEY(operation_id, occurrence_order)
);

CREATE TABLE {{schema}}.photo_set_members (
    set_id TEXT COLLATE "C" NOT NULL,
    asset_id TEXT COLLATE "C" NOT NULL,
    added_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (set_id,asset_id)
);

CREATE INDEX photo_set_members_asset ON {{schema}}.photo_set_members(asset_id,set_id);
CREATE INDEX photo_set_members_added ON {{schema}}.photo_set_members(set_id,added_at DESC,asset_id);

CREATE TABLE {{schema}}.persons (
    key_face_id TEXT COLLATE "C",
    person_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    display_name BYTEA NOT NULL,
    display_name_folded BYTEA NOT NULL,
    origin TEXT COLLATE "C" NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1,
    created_at TEXT COLLATE "C" NOT NULL,
    updated_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.person_identities (
    identity_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    person_id TEXT COLLATE "C" NOT NULL,
    kind TEXT COLLATE "C" NOT NULL,
    value_normalized TEXT COLLATE "C" NOT NULL,
    value_display TEXT COLLATE "C" NOT NULL,
    scope_kind TEXT COLLATE "C" NOT NULL,
    scope_value TEXT COLLATE "C" NOT NULL,
    normalization TEXT COLLATE "C" NOT NULL,
    origin TEXT COLLATE "C" NOT NULL,
    evidence_kind TEXT COLLATE "C" NOT NULL,
    evidence_id BYTEA NOT NULL,
    confidence TEXT COLLATE "C" NOT NULL,
    recorded_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.person_external_identities (
    person_id TEXT COLLATE "C" NOT NULL,
    system TEXT COLLATE "C" NOT NULL,
    archive_id TEXT COLLATE "C" NOT NULL,
    uid TEXT COLLATE "C" NOT NULL,
    uid_kind TEXT COLLATE "C" NOT NULL,
    uid_state TEXT COLLATE "C" NOT NULL,
    last_seen_revision BIGINT,
    display_name_snapshot BYTEA NOT NULL,
    linked_at TEXT COLLATE "C" NOT NULL,
    updated_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (system, archive_id, uid)
);

CREATE TABLE {{schema}}.person_external_uid_aliases (
    system TEXT COLLATE "C" NOT NULL,
    archive_id TEXT COLLATE "C" NOT NULL,
    retired_uid TEXT COLLATE "C" NOT NULL,
    surviving_uid TEXT COLLATE "C" NOT NULL,
    observed_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (system, archive_id, retired_uid)
);

CREATE TABLE {{schema}}.person_aliases (
    retired_person_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    surviving_person_id TEXT COLLATE "C",
    reason TEXT COLLATE "C" NOT NULL,
    retired_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.person_merges (
    merge_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    operation_id TEXT COLLATE "C" NOT NULL UNIQUE,
    request_sha256 TEXT COLLATE "C" NOT NULL,
    survivor_person_id TEXT COLLATE "C" NOT NULL,
    absorbed_person_id TEXT COLLATE "C" NOT NULL,
    absorbed_display_name BYTEA NOT NULL,
    moved_json BYTEA NOT NULL,
    survivor_revision_before BIGINT NOT NULL,
    survivor_revision_after BIGINT NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.custodian_assignments (
    assignment_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    scope_kind TEXT COLLATE "C" NOT NULL,
    ingest_id TEXT COLLATE "C",
    package_id TEXT COLLATE "C",
    package_record_id TEXT COLLATE "C",
    node_id BIGINT,
    content_version_id TEXT COLLATE "C",
    person_id TEXT COLLATE "C",
    raw_label BYTEA NOT NULL,
    raw_label_folded BYTEA NOT NULL,
    rank TEXT COLLATE "C" NOT NULL,
    basis TEXT COLLATE "C" NOT NULL,
    source_ref BYTEA NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1,
    recorded_at TEXT COLLATE "C" NOT NULL,
    retired_at TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.person_document_assertions (
    photo_mark BIGINT NOT NULL DEFAULT 0,
    assertion_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    content_version_id TEXT COLLATE "C" NOT NULL,
    person_id TEXT COLLATE "C" NOT NULL,
    role TEXT COLLATE "C" NOT NULL,
    action TEXT COLLATE "C" NOT NULL,
    note BYTEA NOT NULL,
    recorded_at TEXT COLLATE "C" NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1,
    UNIQUE (content_version_id, person_id, role)
);

CREATE TABLE {{schema}}.photo_faces (
    roll DOUBLE PRECISION,
    facing DOUBLE PRECISION,
    eyes_open BIGINT,
    smile BIGINT,
    detector_fingerprint TEXT COLLATE "C",
    face_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    content_version_id TEXT COLLATE "C" NOT NULL,
    x DOUBLE PRECISION NOT NULL,
    y DOUBLE PRECISION NOT NULL,
    width DOUBLE PRECISION NOT NULL,
    height DOUBLE PRECISION NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1,
    assertion_id TEXT COLLATE "C",
    created_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.person_match_candidates (
    candidate_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    actor_key TEXT COLLATE "C" NOT NULL,
    display_name BYTEA NOT NULL,
    suggested_person_id TEXT COLLATE "C",
    reason TEXT COLLATE "C" NOT NULL,
    evidence_json BYTEA NOT NULL,
    evidence_sha256 TEXT COLLATE "C" NOT NULL,
    occurrence_count BIGINT NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1,
    state TEXT COLLATE "C" NOT NULL,
    decided_person_id TEXT COLLATE "C",
    created_at TEXT COLLATE "C" NOT NULL,
    decided_at TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.document_people_state (
    singleton BIGINT PRIMARY KEY,
    binding_epoch BIGINT NOT NULL,
    publication_epoch BIGINT NOT NULL DEFAULT 1,
    resolver_fingerprint TEXT COLLATE "C" NOT NULL DEFAULT '',
    updated_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.document_people_builds (
    operation_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    request_sha256 TEXT COLLATE "C" NOT NULL,
    resolver_fingerprint TEXT COLLATE "C" NOT NULL,
    target_epoch BIGINT NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    scanned BIGINT NOT NULL DEFAULT 0,
    published BIGINT NOT NULL DEFAULT 0,
    failed BIGINT NOT NULL DEFAULT 0,
    started_at TEXT COLLATE "C" NOT NULL,
    updated_at TEXT COLLATE "C" NOT NULL,
    finished_at TEXT COLLATE "C" NOT NULL DEFAULT ''
);

CREATE TABLE {{schema}}.document_people_generations (
    generation_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    content_version_id TEXT COLLATE "C" NOT NULL,
    inputs_sha256 TEXT COLLATE "C" NOT NULL,
    resolver_fingerprint TEXT COLLATE "C" NOT NULL,
    canonical_json BYTEA NOT NULL,
    checksum TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.document_people_heads (
    content_version_id TEXT COLLATE "C" PRIMARY KEY,
    event_generation_id TEXT COLLATE "C" NOT NULL,
    inputs_sha256 TEXT COLLATE "C" NOT NULL,
    generation_id TEXT COLLATE "C" NOT NULL,
    unresolved_actors BIGINT NOT NULL,
    suppressed_actors BIGINT NOT NULL,
    candidate_overflow BIGINT NOT NULL,
    resolver_fingerprint TEXT COLLATE "C" NOT NULL,
    binding_epoch BIGINT NOT NULL,
    node_revision BIGINT NOT NULL,
    edge_count BIGINT NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    failure_reason TEXT COLLATE "C" NOT NULL,
    published_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.document_people (
    content_version_id TEXT COLLATE "C" NOT NULL,
    node_id BIGINT NOT NULL,
    person_id TEXT COLLATE "C" NOT NULL,
    generation_id TEXT COLLATE "C" NOT NULL,
    role TEXT COLLATE "C" NOT NULL,
    actor_key TEXT COLLATE "C" NOT NULL,
    evidence_kind TEXT COLLATE "C" NOT NULL,
    evidence_id BYTEA NOT NULL,
    confidence TEXT COLLATE "C" NOT NULL,
    basis TEXT COLLATE "C" NOT NULL,
    raw_label BYTEA NOT NULL,
    claim_count BIGINT NOT NULL,
    first_axis_key TEXT COLLATE "C",
    last_axis_key TEXT COLLATE "C",
    sensitive BIGINT NOT NULL,
    PRIMARY KEY (content_version_id, person_id, role, actor_key, evidence_kind, evidence_id)
);

CREATE TABLE {{schema}}.person_splits (
    operation_id TEXT COLLATE "C" PRIMARY KEY NOT NULL,
    request_sha256 TEXT COLLATE "C" NOT NULL,
    receipt_json BYTEA NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.mailbox_containers (
    id BYTEA PRIMARY KEY,
    owner BYTEA NOT NULL,
    sha256 TEXT COLLATE "C" NOT NULL,
    size BIGINT NOT NULL,
    format TEXT COLLATE "C" NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    manifest_sha256 TEXT COLLATE "C" NOT NULL DEFAULT ''
);

CREATE TABLE {{schema}}.mailbox_chunks (
    container_id BYTEA NOT NULL,
    chunk_index BIGINT NOT NULL,
    blob_hash TEXT COLLATE "C" NOT NULL,
    size BIGINT NOT NULL,
    PRIMARY KEY(container_id,chunk_index)
);

CREATE TABLE {{schema}}.mailbox_archives (
    id BYTEA PRIMARY KEY,
    owner BYTEA NOT NULL,
    description BYTEA NOT NULL
);

CREATE TABLE {{schema}}.mailbox_transfer_receipts (
    id TEXT COLLATE "C" PRIMARY KEY,
    archive_id BYTEA NOT NULL,
    source_ref BYTEA NOT NULL,
    target_version_id TEXT COLLATE "C" NOT NULL,
    document_publication_id TEXT COLLATE "C" NOT NULL,
    receipt_json TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.mailbox_jobs (
    id BYTEA PRIMARY KEY,
    owner BYTEA NOT NULL,
    container_id BYTEA NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    claim TEXT COLLATE "C" NOT NULL,
    job_json TEXT COLLATE "C" NOT NULL,
    query_json TEXT COLLATE "C" NOT NULL
);

CREATE INDEX mailbox_jobs_state ON {{schema}}.mailbox_jobs(state,owner,id);

CREATE TABLE {{schema}}.mailbox_occurrences (
    job_id BYTEA NOT NULL,
    ordinal BIGINT NOT NULL,
    receipt_id TEXT COLLATE "C",
    occurrence_json TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(job_id,ordinal)
);

CREATE TABLE {{schema}}.photo_quality_signals (
    content_version_id TEXT COLLATE "C" NOT NULL,
    evaluator_fingerprint TEXT COLLATE "C" NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    focus DOUBLE PRECISION,
    blur DOUBLE PRECISION,
    brightness DOUBLE PRECISION,
    color_red DOUBLE PRECISION,
    color_green DOUBLE PRECISION,
    color_blue DOUBLE PRECISION,
    framing DOUBLE PRECISION,
    aesthetics DOUBLE PRECISION,
    face_reports_json TEXT COLLATE "C",
    face_inputs TEXT COLLATE "C" NOT NULL DEFAULT '',
    PRIMARY KEY(content_version_id,evaluator_fingerprint)
);

CREATE TABLE {{schema}}.photo_hidden_credentials (
    singleton BIGINT PRIMARY KEY,
    passcode_hash TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.photo_hidden_lockout (
    singleton BIGINT PRIMARY KEY,
    locked_until TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.photo_hidden_failures (
    failure_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.person_candidate_faces (
    candidate_id TEXT COLLATE "C" NOT NULL,
    face_id TEXT COLLATE "C" NOT NULL,
    content_version_id TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(candidate_id,face_id,content_version_id)
);

CREATE INDEX person_candidate_faces_face ON {{schema}}.person_candidate_faces(face_id,candidate_id);

CREATE TABLE {{schema}}.photo_checkouts (
    checkout_id TEXT COLLATE "C" PRIMARY KEY,
    selection_json TEXT COLLATE "C" NOT NULL,
    skipped_photos_json TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    skipped_photo_count BIGINT NOT NULL DEFAULT 0,
    byte_limit BIGINT NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    destination TEXT COLLATE "C",
    operation_id TEXT COLLATE "C",
    last_operation_id TEXT COLLATE "C",
    destination_identity TEXT COLLATE "C" NOT NULL DEFAULT '',
    destination_reserved BIGINT NOT NULL DEFAULT 0,
    retirement_requested BIGINT NOT NULL DEFAULT 0,
    state TEXT COLLATE "C" NOT NULL DEFAULT 'unbound',
    error TEXT COLLATE "C" NOT NULL DEFAULT '',
    retention_released BIGINT NOT NULL DEFAULT 0,
    retired_at TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.photo_checkout_entries (
    checkout_id TEXT COLLATE "C" NOT NULL,
    file_id TEXT COLLATE "C" NOT NULL,
    asset_id TEXT COLLATE "C" NOT NULL,
    version_id TEXT COLLATE "C" NOT NULL,
    blob_hash TEXT COLLATE "C" NOT NULL,
    sidecar_of_file_id TEXT COLLATE "C",
    size BIGINT NOT NULL,
    relative_path TEXT COLLATE "C" NOT NULL,
    published BIGINT NOT NULL DEFAULT 0,
    base_held BIGINT NOT NULL DEFAULT 0,
    observed_identity TEXT COLLATE "C" NOT NULL DEFAULT '',
    observed_hash TEXT COLLATE "C" NOT NULL DEFAULT '',
    observed_size BIGINT NOT NULL DEFAULT 0,
    observed_mtime TEXT COLLATE "C" NOT NULL DEFAULT '',
    observed_since TEXT COLLATE "C" NOT NULL DEFAULT '',
    working_state TEXT COLLATE "C" NOT NULL DEFAULT 'unobserved',
    PRIMARY KEY (checkout_id,file_id)
);

CREATE TABLE {{schema}}.photo_suggestions (
    id                   BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    suggestion_id        TEXT COLLATE "C" NOT NULL UNIQUE,
    content_version_id   TEXT COLLATE "C" NOT NULL,
    producer_fingerprint TEXT COLLATE "C" NOT NULL,
    rotation             BIGINT,
    caption              TEXT COLLATE "C" NOT NULL DEFAULT '',
    tags_json            TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    visible_text         TEXT COLLATE "C" NOT NULL DEFAULT '',
    dismissed            BIGINT NOT NULL DEFAULT 0,
    caption_resolved     BIGINT NOT NULL DEFAULT 0,
    resolved_tags_json   TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    awaiting             BIGINT NOT NULL DEFAULT 0,
    text_settled         BIGINT NOT NULL DEFAULT 0,
    created_at           TEXT COLLATE "C" NOT NULL,
    UNIQUE (content_version_id, producer_fingerprint)
);

ALTER TABLE {{schema}}.export_chunks ADD FOREIGN KEY (source_id) REFERENCES {{schema}}.export_sources(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.export_members ADD FOREIGN KEY (source_id) REFERENCES {{schema}}.export_sources(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.export_members ADD FOREIGN KEY (version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.export_members ADD FOREIGN KEY (blob_hash) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.export_plans ADD FOREIGN KEY (source_id) REFERENCES {{schema}}.export_sources(id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.export_documents ADD FOREIGN KEY (plan_id) REFERENCES {{schema}}.export_plans(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.export_role_roots ADD FOREIGN KEY (plan_id) REFERENCES {{schema}}.export_plans(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.export_role_roots ADD FOREIGN KEY (blob_hash) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.export_jobs ADD FOREIGN KEY (plan_id) REFERENCES {{schema}}.export_plans(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.collection_snapshots ADD FOREIGN KEY (vault_uid) REFERENCES {{schema}}.vault_metadata(vault_uid) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.collection_snapshots ADD FOREIGN KEY (predecessor_id) REFERENCES {{schema}}.collection_snapshots(snapshot_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.collection_snapshot_members ADD FOREIGN KEY (snapshot_id) REFERENCES {{schema}}.collection_snapshots(snapshot_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.collection_snapshot_members ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.collection_snapshot_representations ADD FOREIGN KEY (snapshot_id, occurrence_id)
        REFERENCES {{schema}}.collection_snapshot_members(snapshot_id, occurrence_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.packages ADD FOREIGN KEY (snapshot_id) REFERENCES {{schema}}.collection_snapshots(snapshot_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.packages ADD FOREIGN KEY (predecessor_package_id) REFERENCES {{schema}}.packages(package_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.packages ADD FOREIGN KEY (ingest_id) REFERENCES {{schema}}.ingests(id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.package_volumes ADD FOREIGN KEY (package_id) REFERENCES {{schema}}.packages(package_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.bates_namespace_cursors ADD FOREIGN KEY (namespace_id) REFERENCES {{schema}}.bates_namespaces(namespace_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.bates_allocations ADD FOREIGN KEY (namespace_id) REFERENCES {{schema}}.bates_namespaces(namespace_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.bates_allocations ADD FOREIGN KEY (snapshot_id) REFERENCES {{schema}}.collection_snapshots(snapshot_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.bates_page_labels ADD FOREIGN KEY (allocation_id) REFERENCES {{schema}}.bates_allocations(allocation_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.bates_page_labels ADD FOREIGN KEY (namespace_id) REFERENCES {{schema}}.bates_namespaces(namespace_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.bates_artifacts ADD FOREIGN KEY (allocation_id) REFERENCES {{schema}}.bates_allocations(allocation_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.bates_artifacts ADD FOREIGN KEY (blob_hash) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.bates_artifact_pages ADD FOREIGN KEY (artifact_id) REFERENCES {{schema}}.bates_artifacts(artifact_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.package_records ADD FOREIGN KEY (package_id) REFERENCES {{schema}}.packages(package_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.package_labels ADD FOREIGN KEY (package_id) REFERENCES {{schema}}.packages(package_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.package_labels ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.package_import_jobs ADD FOREIGN KEY (package_id) REFERENCES {{schema}}.packages(package_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.package_import_receipts ADD FOREIGN KEY (package_id) REFERENCES {{schema}}.packages(package_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.package_import_receipts ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.page_documents ADD FOREIGN KEY (version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.page_frames ADD FOREIGN KEY (version_id) REFERENCES {{schema}}.page_documents(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.page_images ADD FOREIGN KEY (recipe_sha256) REFERENCES {{schema}}.page_recipes(checksum) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.page_images ADD FOREIGN KEY (blob_hash) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.page_images ADD FOREIGN KEY(version_id,page) REFERENCES {{schema}}.page_frames(version_id,page) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.page_render_jobs ADD FOREIGN KEY (node_id) REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.page_render_jobs ADD FOREIGN KEY (version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.storage_operations ADD FOREIGN KEY (source_store_id) REFERENCES {{schema}}.blob_stores(store_id) ON DELETE SET NULL DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.media_source_versions ADD FOREIGN KEY (source_id) REFERENCES {{schema}}.media_sources(source_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.media_source_versions ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.media_occurrences ADD FOREIGN KEY (source_id) REFERENCES {{schema}}.media_sources(source_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.media_occurrences ADD FOREIGN KEY (source_version_id) REFERENCES {{schema}}.media_source_versions(source_version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.media_input_artifacts ADD FOREIGN KEY (occurrence_id) REFERENCES {{schema}}.media_occurrences(occurrence_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.media_input_artifacts ADD FOREIGN KEY (source_id) REFERENCES {{schema}}.media_sources(source_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.media_input_artifacts ADD FOREIGN KEY (source_version_id) REFERENCES {{schema}}.media_source_versions(source_version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.media_input_artifacts ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.media_operations ADD FOREIGN KEY (source_id) REFERENCES {{schema}}.media_sources(source_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.visual_preview_generations ADD FOREIGN KEY (vault_uid) REFERENCES {{schema}}.vault_metadata(vault_uid) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.visual_preview_generations ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.visual_preview_generations ADD FOREIGN KEY (source_sha256) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.visual_preview_generations ADD FOREIGN KEY (output_blob_hash) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.visual_preview_heads ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.visual_preview_heads ADD FOREIGN KEY (content_version_id, generation_id)
        REFERENCES {{schema}}.visual_preview_generations(content_version_id, generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.collection_labels ADD FOREIGN KEY (ingest_id) REFERENCES {{schema}}.ingests(id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.watch_sources ADD FOREIGN KEY (node_id) REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.push_sources ADD FOREIGN KEY (node_id) REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.push_sources ADD FOREIGN KEY (provenance_identity) REFERENCES {{schema}}.provenance(identity) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.current_processing_incarnation ADD FOREIGN KEY (incarnation_id) REFERENCES {{schema}}.processing_incarnations(incarnation_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.processing_consent_grants ADD FOREIGN KEY (vault_uid) REFERENCES {{schema}}.vault_metadata(vault_uid) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.processing_consent_grants ADD FOREIGN KEY (incarnation_id) REFERENCES {{schema}}.processing_incarnations(incarnation_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.processing_consent_revocations ADD FOREIGN KEY (vault_uid) REFERENCES {{schema}}.vault_metadata(vault_uid) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.processing_consent_revocations ADD FOREIGN KEY (incarnation_id) REFERENCES {{schema}}.processing_incarnations(incarnation_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_builds ADD FOREIGN KEY (vault_uid) REFERENCES {{schema}}.vault_metadata(vault_uid) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_builds ADD FOREIGN KEY (source_sha256) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_artifacts ADD FOREIGN KEY (build_id) REFERENCES {{schema}}.rendition_builds(build_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_artifacts ADD FOREIGN KEY (blob_hash) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_units ADD FOREIGN KEY (build_id) REFERENCES {{schema}}.rendition_builds(build_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_lexical_segments ADD FOREIGN KEY (build_id, unit_id)
        REFERENCES {{schema}}.rendition_units(build_id, unit_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_attachments ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_attachments ADD FOREIGN KEY (profile_fingerprint) REFERENCES {{schema}}.processing_profiles(profile_fingerprint) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_attachments ADD FOREIGN KEY (vault_uid, build_id)
        REFERENCES {{schema}}.rendition_builds(vault_uid, build_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_heads ADD FOREIGN KEY (content_version_id, profile_fingerprint, attachment_id)
        REFERENCES {{schema}}.rendition_attachments(
            content_version_id, profile_fingerprint, attachment_id
        ) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_input_generations ADD FOREIGN KEY (generation_blob_hash) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_input_generations ADD FOREIGN KEY (profile_fingerprint) REFERENCES {{schema}}.processing_profiles(profile_fingerprint) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_jobs ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_jobs ADD FOREIGN KEY (profile_fingerprint) REFERENCES {{schema}}.processing_profiles(profile_fingerprint) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_jobs ADD FOREIGN KEY (generation_id) REFERENCES {{schema}}.embedding_input_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_jobs ADD FOREIGN KEY (vector_space_id) REFERENCES {{schema}}.embedding_vector_spaces(vector_space_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_generation_inputs ADD FOREIGN KEY (generation_id) REFERENCES {{schema}}.embedding_input_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_explicit_requests ADD FOREIGN KEY (generation_id) REFERENCES {{schema}}.embedding_input_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_vector_sets ADD FOREIGN KEY (vector_space_id) REFERENCES {{schema}}.embedding_vector_spaces(vector_space_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_vector_sets ADD FOREIGN KEY (payload_blob_hash) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_vector_rows ADD FOREIGN KEY (vector_set_id) REFERENCES {{schema}}.embedding_vector_sets(vector_set_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_sets ADD FOREIGN KEY (vault_uid) REFERENCES {{schema}}.vault_metadata(vault_uid) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_sets ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_sets ADD FOREIGN KEY (profile_fingerprint) REFERENCES {{schema}}.processing_profiles(profile_fingerprint) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_sets ADD FOREIGN KEY (vector_space_id) REFERENCES {{schema}}.embedding_vector_spaces(vector_space_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_sets ADD FOREIGN KEY (input_generation_id) REFERENCES {{schema}}.embedding_input_generations(generation_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_sets ADD FOREIGN KEY (vector_set_id) REFERENCES {{schema}}.embedding_vector_sets(vector_set_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_heads ADD FOREIGN KEY (embedding_set_id) REFERENCES {{schema}}.embedding_sets(embedding_set_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_heads ADD FOREIGN KEY (vector_space_id) REFERENCES {{schema}}.embedding_vector_spaces(vector_space_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_heads ADD FOREIGN KEY (profile_fingerprint) REFERENCES {{schema}}.processing_profiles(profile_fingerprint) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_failures ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.embedding_failures ADD FOREIGN KEY (profile_fingerprint) REFERENCES {{schema}}.processing_profiles(profile_fingerprint) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_lexical_index ADD FOREIGN KEY (build_id) REFERENCES {{schema}}.rendition_builds(build_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_lexical_generation_manifests ADD FOREIGN KEY (generation_id) REFERENCES {{schema}}.rendition_lexical_generations(generation_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_lexical_heads ADD FOREIGN KEY (generation_id) REFERENCES {{schema}}.rendition_lexical_generations(generation_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_lexical_superseded ADD FOREIGN KEY (generation_id) REFERENCES {{schema}}.rendition_lexical_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_jobs ADD FOREIGN KEY (vault_uid) REFERENCES {{schema}}.vault_metadata(vault_uid) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_jobs ADD FOREIGN KEY (source_sha256) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_job_waiters ADD FOREIGN KEY (job_id) REFERENCES {{schema}}.rendition_jobs(job_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_job_waiters ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.rendition_job_waiters ADD FOREIGN KEY (profile_fingerprint) REFERENCES {{schema}}.processing_profiles(profile_fingerprint) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.saved_query_runs ADD FOREIGN KEY (saved_query_id) REFERENCES {{schema}}.saved_queries(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_part_artifacts ADD FOREIGN KEY (generation_id) REFERENCES {{schema}}.email_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_part_artifacts ADD FOREIGN KEY (blob_hash) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_attachments ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_attachments ADD FOREIGN KEY (generation_id) REFERENCES {{schema}}.email_generations(generation_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_heads ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_heads ADD FOREIGN KEY (content_version_id, attachment_id)
        REFERENCES {{schema}}.email_attachments(content_version_id, attachment_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_body_results ADD FOREIGN KEY (email_attachment_id) REFERENCES {{schema}}.email_attachments(attachment_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_body_results ADD FOREIGN KEY (rendition_attachment_id) REFERENCES {{schema}}.rendition_attachments(attachment_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_document_publications ADD FOREIGN KEY (parent_version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_document_publications ADD FOREIGN KEY (email_attachment_id) REFERENCES {{schema}}.email_attachments(attachment_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_document_relations ADD FOREIGN KEY (operation_id) REFERENCES {{schema}}.email_document_publications(operation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.email_document_relations ADD FOREIGN KEY (child_version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.photo_set_members ADD FOREIGN KEY (set_id) REFERENCES {{schema}}.photo_sets(set_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.photo_set_members ADD FOREIGN KEY (asset_id) REFERENCES {{schema}}.photo_assets(asset_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.persons ADD FOREIGN KEY (key_face_id) REFERENCES {{schema}}.photo_faces(face_id) ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE {{schema}}.person_identities ADD FOREIGN KEY (person_id) REFERENCES {{schema}}.persons(person_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.person_external_identities ADD FOREIGN KEY (person_id) REFERENCES {{schema}}.persons(person_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.custodian_assignments ADD FOREIGN KEY (ingest_id) REFERENCES {{schema}}.ingests(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.custodian_assignments ADD FOREIGN KEY (node_id) REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.custodian_assignments ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.custodian_assignments ADD FOREIGN KEY (person_id) REFERENCES {{schema}}.persons(person_id) ON DELETE SET NULL DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.person_document_assertions ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.person_document_assertions ADD FOREIGN KEY (person_id) REFERENCES {{schema}}.persons(person_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.photo_faces ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.photo_faces ADD FOREIGN KEY (assertion_id) REFERENCES {{schema}}.person_document_assertions(assertion_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.document_people_generations ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.document_people_heads ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.document_people ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.document_people ADD FOREIGN KEY (node_id) REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.document_people ADD FOREIGN KEY (person_id) REFERENCES {{schema}}.persons(person_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.mailbox_chunks ADD FOREIGN KEY (container_id) REFERENCES {{schema}}.mailbox_containers(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.mailbox_chunks ADD FOREIGN KEY (blob_hash) REFERENCES {{schema}}.blobs(hash) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.mailbox_transfer_receipts ADD FOREIGN KEY (archive_id) REFERENCES {{schema}}.mailbox_archives(id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.mailbox_transfer_receipts ADD FOREIGN KEY (target_version_id) REFERENCES {{schema}}.content_versions(version_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.mailbox_transfer_receipts ADD FOREIGN KEY (document_publication_id) REFERENCES {{schema}}.email_document_publications(operation_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.mailbox_jobs ADD FOREIGN KEY (container_id) REFERENCES {{schema}}.mailbox_containers(id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.mailbox_occurrences ADD FOREIGN KEY (job_id) REFERENCES {{schema}}.mailbox_jobs(id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.mailbox_occurrences ADD FOREIGN KEY (receipt_id) REFERENCES {{schema}}.mailbox_transfer_receipts(id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.photo_quality_signals ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.person_candidate_faces ADD FOREIGN KEY (candidate_id) REFERENCES {{schema}}.person_match_candidates(candidate_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.photo_checkout_entries ADD FOREIGN KEY (checkout_id) REFERENCES {{schema}}.photo_checkouts(checkout_id) DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE {{schema}}.photo_suggestions ADD FOREIGN KEY (content_version_id) REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

CREATE UNIQUE INDEX package_import_receipts_record ON {{schema}}.package_import_receipts(package_id, record_key);

CREATE UNIQUE INDEX one_primary_blob_store ON {{schema}}.blob_stores((1)) WHERE role = 'primary';

CREATE UNIQUE INDEX person_identities_identifier ON {{schema}}.person_identities(person_id, kind, scope_kind, scope_value, value_normalized) WHERE kind <> 'name_alias';

CREATE UNIQUE INDEX person_identities_alias ON {{schema}}.person_identities(person_id, value_normalized) WHERE kind = 'name_alias';

CREATE UNIQUE INDEX person_external_current ON {{schema}}.person_external_identities(person_id, system, archive_id) WHERE uid_state = 'current';

CREATE UNIQUE INDEX custodian_primary_collection ON {{schema}}.custodian_assignments(ingest_id) WHERE scope_kind='collection' AND rank='primary' AND retired_at IS NULL;

CREATE UNIQUE INDEX custodian_primary_package ON {{schema}}.custodian_assignments(package_id, package_record_id) WHERE scope_kind='package' AND rank='primary' AND retired_at IS NULL;

CREATE UNIQUE INDEX custodian_primary_document ON {{schema}}.custodian_assignments(content_version_id) WHERE scope_kind='document' AND rank='primary' AND retired_at IS NULL;

CREATE UNIQUE INDEX person_candidate_identity ON {{schema}}.person_match_candidates(actor_key, suggested_person_id, reason, evidence_sha256) WHERE suggested_person_id IS NOT NULL;

CREATE UNIQUE INDEX person_candidate_identity_unsuggested ON {{schema}}.person_match_candidates(actor_key, reason, evidence_sha256) WHERE suggested_person_id IS NULL;

CREATE TABLE {{schema}}.blob_locations (
    blob_hash    TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.blobs(hash) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    store_id     TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.blob_stores(store_id) DEFERRABLE INITIALLY IMMEDIATE,
    generation   TEXT COLLATE "C" NOT NULL,
    kind         TEXT COLLATE "C" NOT NULL,
    encoding     TEXT COLLATE "C",
    stored_size  BIGINT NOT NULL,
    pack_eligible BIGINT NOT NULL,
    PRIMARY KEY (blob_hash, store_id)
);

CREATE TABLE {{schema}}.blob_packs (
    store_id     TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.blob_stores(store_id) DEFERRABLE INITIALLY IMMEDIATE,
    pack_id      TEXT COLLATE "C" NOT NULL,
    entry_count  BIGINT NOT NULL,
    stored_bytes BIGINT NOT NULL,
    created_at   TEXT COLLATE "C" NOT NULL,
    scan_hash             TEXT COLLATE "C" NOT NULL DEFAULT '',
    live_entries          BIGINT NOT NULL DEFAULT 0,
    live_stored_bytes     BIGINT NOT NULL DEFAULT 0,
    live_raw_bytes        BIGINT NOT NULL DEFAULT 0,
    max_live_stored_len   BIGINT NOT NULL DEFAULT 0,
    max_live_raw_len      BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (store_id, pack_id)
);

CREATE TABLE {{schema}}.blob_pack_entries (
    blob_hash   TEXT COLLATE "C" NOT NULL,
    store_id    TEXT COLLATE "C" NOT NULL,
    pack_id     TEXT COLLATE "C" NOT NULL,
    pack_offset BIGINT NOT NULL,
    stored_len  BIGINT NOT NULL,
    raw_len     BIGINT NOT NULL,
    flags       BIGINT NOT NULL,
    crc32c      BIGINT NOT NULL,
    PRIMARY KEY (blob_hash, store_id),
    FOREIGN KEY (store_id, pack_id)
        REFERENCES {{schema}}.blob_packs(store_id, pack_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE {{schema}}.rendition_blob_staging (
    blob_hash TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.blobs(hash) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE {{schema}}.derivative_blob_purge_pending (
    blob_hash TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.blobs(hash) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE {{schema}}.text_extraction_queue (
    blob_hash       TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.blobs(hash) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    next_attempt_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.text_searchable_versions (
    version_id TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE {{schema}}.photo_timeline (
    file_id       TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.photo_files(file_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    sort_key      TEXT COLLATE "C" NOT NULL,
    day           TEXT COLLATE "C" NOT NULL,
    modified_time TEXT COLLATE "C",
    folder_key    TEXT COLLATE "C"
);

CREATE TABLE {{schema}}.photo_source_claims (
    file_id TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.photo_files(file_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    original_path BYTEA,
    original_mtime TEXT COLLATE "C",
    folder_key TEXT COLLATE "C"
);

CREATE INDEX blob_locations_store
    ON {{schema}}.blob_locations(store_id, blob_hash);

CREATE INDEX blob_pack_entries_pack
    ON {{schema}}.blob_pack_entries(store_id, pack_id, blob_hash);

CREATE INDEX blob_pack_entries_store_hash
    ON {{schema}}.blob_pack_entries(store_id, blob_hash);

CREATE INDEX blob_packs_dead_scan
ON {{schema}}.blob_packs(store_id, scan_hash, pack_id) WHERE live_entries=0;

CREATE INDEX blob_packs_live_scan
ON {{schema}}.blob_packs(store_id, scan_hash, pack_id) WHERE live_entries>0;

CREATE INDEX photo_timeline_sort_key ON {{schema}}.photo_timeline(sort_key);

CREATE INDEX photo_timeline_folder ON {{schema}}.photo_timeline(folder_key, sort_key) WHERE folder_key IS NOT NULL;

CREATE INDEX derivative_purge_suppressions_active_source
    ON {{schema}}.derivative_purge_suppressions(source_sha256, profile_fingerprint)
    WHERE active = 1;

CREATE TABLE IF NOT EXISTS {{schema}}.vault_change_head (
    singleton BIGINT PRIMARY KEY,
    epoch TEXT COLLATE "C" NOT NULL
);
CREATE TABLE IF NOT EXISTS {{schema}}.vault_changes (
    seq BIGINT PRIMARY KEY,
    kind TEXT COLLATE "C" NOT NULL,
    node_id BIGINT NOT NULL,
    node_revision BIGINT NOT NULL
);

-- Derived event catalogs invalidated by provenance changes.
CREATE TABLE {{schema}}.document_event_state (
    singleton BIGINT PRIMARY KEY, contract_version TEXT COLLATE "C" NOT NULL,
    deriver_fingerprint TEXT COLLATE "C" NOT NULL, input_epoch BIGINT NOT NULL,
    publication_epoch BIGINT NOT NULL, updated_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.document_event_generations (
    generation_id TEXT COLLATE "C" PRIMARY KEY,
    content_version_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    contract_version TEXT COLLATE "C" NOT NULL, deriver_fingerprint TEXT COLLATE "C" NOT NULL, inputs_sha256 TEXT COLLATE "C" NOT NULL,
    document_kind TEXT COLLATE "C" NOT NULL,
    canonical_json BYTEA NOT NULL,
    checksum TEXT COLLATE "C" NOT NULL, event_count BIGINT NOT NULL, created_at TEXT COLLATE "C" NOT NULL,
    UNIQUE (content_version_id, generation_id)
);

CREATE TABLE {{schema}}.document_event_heads (
    content_version_id TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    generation_id TEXT COLLATE "C" NOT NULL UNIQUE REFERENCES {{schema}}.document_event_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    input_epoch BIGINT NOT NULL, published_at TEXT COLLATE "C" NOT NULL,
    FOREIGN KEY (content_version_id, generation_id)
        REFERENCES {{schema}}.document_event_generations(content_version_id, generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE {{schema}}.document_events (
    generation_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.document_event_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    event_id TEXT COLLATE "C" NOT NULL, source_key BYTEA NOT NULL, date_kind TEXT COLLATE "C" NOT NULL,
    source_kind_raw BYTEA NOT NULL, date_value TEXT COLLATE "C" NOT NULL, raw_value BYTEA NOT NULL,
    precision TEXT COLLATE "C" NOT NULL, fraction_digits BIGINT NOT NULL,
    timezone_kind TEXT COLLATE "C" NOT NULL, zone_text BYTEA NOT NULL, offset_seconds BIGINT,
    axis_key TEXT COLLATE "C" NOT NULL, utc_key TEXT COLLATE "C", claim_basis TEXT COLLATE "C" NOT NULL, parse_confidence TEXT COLLATE "C" NOT NULL,
    evidence_kind TEXT COLLATE "C" NOT NULL, evidence_id BYTEA NOT NULL, evidence_sha256 TEXT COLLATE "C" NOT NULL,
    evidence_locator BYTEA NOT NULL, sensitive BIGINT NOT NULL,
    PRIMARY KEY (generation_id, event_id),
    UNIQUE (generation_id, source_key, date_kind)
);

CREATE TABLE {{schema}}.document_event_actors (
    generation_id TEXT COLLATE "C" NOT NULL, event_id TEXT COLLATE "C" NOT NULL, role TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL, actor_key TEXT COLLATE "C" NOT NULL,
    display_name BYTEA NOT NULL, address BYTEA NOT NULL, claim_json BYTEA NOT NULL,
    evidence_kind TEXT COLLATE "C" NOT NULL, evidence_id BYTEA NOT NULL,
    sensitive BIGINT NOT NULL,
    PRIMARY KEY (generation_id, event_id, role, ordinal),
    FOREIGN KEY (generation_id, event_id)
        REFERENCES {{schema}}.document_events(generation_id, event_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE {{schema}}.document_event_primaries (
    generation_id TEXT COLLATE "C" NOT NULL, scope_class TEXT COLLATE "C" NOT NULL, disclosure TEXT COLLATE "C" NOT NULL,
    event_id TEXT COLLATE "C" NOT NULL, rule_id TEXT COLLATE "C" NOT NULL, reason BYTEA NOT NULL,
    PRIMARY KEY (generation_id, scope_class, disclosure),
    FOREIGN KEY (generation_id, event_id)
        REFERENCES {{schema}}.document_events(generation_id, event_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE {{schema}}.document_event_dirty (
    content_version_id TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    revision BIGINT NOT NULL, reason TEXT COLLATE "C" NOT NULL
);

-- Permanent document cleanup follows these references for retention checks and
-- cascades. PostgreSQL does not create indexes for foreign-key child columns.
CREATE INDEX nodes_trash_parent ON {{schema}}.nodes(trash_parent);
CREATE INDEX collection_snapshot_members_version ON {{schema}}.collection_snapshot_members(content_version_id);
CREATE INDEX export_members_version ON {{schema}}.export_members(version_id);
CREATE INDEX package_labels_version ON {{schema}}.package_labels(content_version_id);
CREATE INDEX package_import_receipts_version ON {{schema}}.package_import_receipts(content_version_id);
CREATE INDEX media_versions_content ON {{schema}}.media_source_versions(content_version_id, source_id);
CREATE INDEX media_occurrences_principal ON {{schema}}.media_occurrences(caller_principal, visible, source_id, occurrence_id);
CREATE INDEX media_occurrences_source ON {{schema}}.media_occurrences(source_id, visible, caller_principal, occurrence_id);
CREATE INDEX media_operations_source_admission ON {{schema}}.media_operations(principal, source_id, created_at);
CREATE INDEX media_input_artifacts_version ON {{schema}}.media_input_artifacts(content_version_id);
CREATE INDEX mailbox_transfer_receipts_version ON {{schema}}.mailbox_transfer_receipts(target_version_id);
CREATE INDEX page_render_jobs_node ON {{schema}}.page_render_jobs(node_id);
CREATE INDEX page_render_jobs_version ON {{schema}}.page_render_jobs(version_id);
CREATE INDEX rendition_job_waiters_job ON {{schema}}.rendition_job_waiters(job_id, state, waiter_id);
CREATE INDEX rendition_job_waiters_content_version ON {{schema}}.rendition_job_waiters(content_version_id, job_id);
CREATE INDEX embedding_sets_content_version ON {{schema}}.embedding_sets(content_version_id, embedding_set_id);
CREATE INDEX embedding_heads_set ON {{schema}}.embedding_heads(embedding_set_id);

-- Blob deletion checks every referencing table.
CREATE INDEX export_members_blob ON {{schema}}.export_members(blob_hash);
CREATE INDEX export_role_roots_blob ON {{schema}}.export_role_roots(blob_hash);
CREATE INDEX bates_artifacts_blob ON {{schema}}.bates_artifacts(blob_hash);
CREATE INDEX page_images_blob ON {{schema}}.page_images(blob_hash);
CREATE INDEX visual_preview_generations_source ON {{schema}}.visual_preview_generations(source_sha256);
CREATE INDEX embedding_input_generations_blob ON {{schema}}.embedding_input_generations(generation_blob_hash);
CREATE INDEX rendition_jobs_source ON {{schema}}.rendition_jobs(source_sha256);
CREATE INDEX mailbox_chunks_blob ON {{schema}}.mailbox_chunks(blob_hash);
CREATE INDEX visual_preview_generations_output
    ON {{schema}}.visual_preview_generations(output_blob_hash, generation_id)
    WHERE output_blob_hash IS NOT NULL;

CREATE INDEX embedding_jobs_ready
    ON {{schema}}.embedding_jobs(state,available_at,job_id);

CREATE INDEX embedding_jobs_failure_state
    ON {{schema}}.embedding_jobs(vector_space_id,failure_code,state,available_at,job_id);

CREATE INDEX embedding_jobs_vector_state_ready
    ON {{schema}}.embedding_jobs(vector_space_id,state,available_at,job_id);

CREATE INDEX embedding_jobs_generation
    ON {{schema}}.embedding_jobs(generation_id);

CREATE INDEX embedding_jobs_vector_space
    ON {{schema}}.embedding_jobs(vector_space_id);

CREATE INDEX embedding_vector_sets_payload
    ON {{schema}}.embedding_vector_sets(payload_blob_hash, vector_set_id);

CREATE INDEX embedding_sets_input_generation
    ON {{schema}}.embedding_sets(input_generation_id, embedding_set_id);

CREATE INDEX embedding_sets_vector_set
    ON {{schema}}.embedding_sets(vector_set_id, embedding_set_id);

CREATE INDEX embedding_sets_vector_space
    ON {{schema}}.embedding_sets(vector_space_id, embedding_set_id);

CREATE INDEX email_body_results_rendition ON {{schema}}.email_body_results(rendition_attachment_id);
CREATE INDEX email_document_publications_attachment ON {{schema}}.email_document_publications(email_attachment_id);
CREATE INDEX email_document_publications_parent ON {{schema}}.email_document_publications(parent_version_id);
CREATE INDEX email_document_relations_child ON {{schema}}.email_document_relations(child_version_id);
CREATE INDEX custodian_assignments_node ON {{schema}}.custodian_assignments(node_id);
CREATE INDEX custodian_assignments_version ON {{schema}}.custodian_assignments(content_version_id);
CREATE INDEX document_people_node ON {{schema}}.document_people(node_id);
CREATE INDEX document_people_generations_version ON {{schema}}.document_people_generations(content_version_id);
CREATE INDEX document_event_generations_version ON {{schema}}.document_event_generations(content_version_id);
CREATE INDEX photo_assets_display_file ON {{schema}}.photo_assets(display_file_id);
CREATE INDEX photo_assets_display_override_file ON {{schema}}.photo_assets(display_override_file_id);
CREATE INDEX photo_faces_version ON {{schema}}.photo_faces(content_version_id, face_id);
CREATE INDEX person_candidate_faces_version ON {{schema}}.person_candidate_faces(content_version_id, candidate_id);
CREATE INDEX photo_checkout_entries_version ON {{schema}}.photo_checkout_entries(version_id);
CREATE INDEX photo_change_receipts_checkout_commit ON {{schema}}.photo_change_receipts(
    (query_json::jsonb #>> '{operation_id}'), (query_json::jsonb #>> '{file_id}')
) WHERE operation='checkout_commit';

-- Exact cleanup survives removal of logical blob membership.
CREATE TABLE {{schema}}.gc_loose_retirements (
    store_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.blob_stores(store_id) DEFERRABLE INITIALLY IMMEDIATE,
    blob_hash TEXT COLLATE "C" NOT NULL,
    loose_encoding BIGINT NOT NULL,
    PRIMARY KEY (store_id, blob_hash, loose_encoding)
);

CREATE TABLE {{schema}}.derivative_pack_purge_pending (
    store_id TEXT COLLATE "C" NOT NULL,
    pack_id TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (store_id, pack_id),
    FOREIGN KEY (store_id, pack_id) REFERENCES {{schema}}.blob_packs(store_id, pack_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE {{schema}}.photo_technical_metadata_state (
    singleton         bigint PRIMARY KEY,
    projection_recipe text COLLATE "C" NOT NULL
);

CREATE TABLE {{schema}}.document_event_builds (
    operation_id text COLLATE "C" PRIMARY KEY, request_sha256 text COLLATE "C" NOT NULL, deriver_fingerprint text COLLATE "C" NOT NULL,
    state text COLLATE "C" NOT NULL, target_epoch bigint NOT NULL,
    scanned bigint NOT NULL, published bigint NOT NULL, unavailable bigint NOT NULL,
    failed bigint NOT NULL, started_at text COLLATE "C" NOT NULL, updated_at text COLLATE "C" NOT NULL, finished_at text COLLATE "C"
);

CREATE TABLE {{schema}}.document_event_attempts (
    content_version_id text COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    input_epoch bigint NOT NULL, input_revision bigint NOT NULL, inputs_sha256 text COLLATE "C" NOT NULL,
    state text COLLATE "C" NOT NULL, diagnostic_json bytea NOT NULL, attempted_at text COLLATE "C" NOT NULL
);

CREATE INDEX processing_consent_grants_authority
    ON {{schema}}.processing_consent_grants(
        vault_uid, incarnation_id, principal, scope, profile_fingerprint,
        disclosure_fingerprint, input_classes_json, retained_classes_json,
        issued_at, grant_id
    );

CREATE INDEX processing_consent_grants_set
    ON {{schema}}.processing_consent_grants(consent_set_id, grant_id);

CREATE INDEX processing_consent_revocations_scope
    ON {{schema}}.processing_consent_revocations(
        vault_uid, incarnation_id, principal, scope, fence
    );

CREATE INDEX rendition_builds_source
    ON {{schema}}.rendition_builds(source_sha256, build_id);

CREATE INDEX rendition_artifacts_blob
    ON {{schema}}.rendition_artifacts(blob_hash, build_id);

CREATE INDEX rendition_jobs_claimable
    ON {{schema}}.rendition_jobs(state, available_at, lease_expires_at, job_id);

CREATE INDEX rendition_jobs_lexical_generation
    ON {{schema}}.rendition_jobs(lexical_generation_id);

CREATE INDEX current_rendition_roots_target
    ON {{schema}}.current_rendition_roots(target_kind, target_id, root_kind);

CREATE INDEX current_rendition_roots_expiry
    ON {{schema}}.current_rendition_roots(expires_at)
    WHERE expires_at IS NOT NULL;

CREATE INDEX page_render_jobs_pending ON {{schema}}.page_render_jobs(state,created_at,id);
CREATE INDEX page_render_jobs_request ON {{schema}}.page_render_jobs(request_sha256);
CREATE INDEX email_part_artifacts_blob ON {{schema}}.email_part_artifacts(blob_hash);
CREATE INDEX email_attachments_generation ON {{schema}}.email_attachments(generation_id);
CREATE INDEX content_versions_email_mime ON {{schema}}.content_versions(version_id)
    WHERE strpos(lower(encode(COALESCE(mime_type,''),'escape')),'message/rfc822')>0;

-- Local import receipts may be pruned only after physical cleanup is complete.
CREATE TABLE {{schema}}.storage_operation_cleanup (
    operation_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.storage_operations(operation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    store_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.blob_stores(store_id) DEFERRABLE INITIALLY IMMEDIATE,
    loose_hash TEXT COLLATE "C" NOT NULL DEFAULT '',
    loose_encoding BIGINT NOT NULL DEFAULT 0,
    pack_id TEXT COLLATE "C" NOT NULL DEFAULT '',
    PRIMARY KEY (operation_id, store_id, loose_hash, loose_encoding, pack_id)
);
CREATE INDEX storage_operations_state ON {{schema}}.storage_operations(state,created_at,operation_id);
CREATE INDEX storage_operations_retention ON {{schema}}.storage_operations(retention_until) WHERE retention_until IS NOT NULL;

CREATE INDEX content_versions_photo_size ON {{schema}}.content_versions(size);

-- Worker intent and completion are rebuilt after restoring retained metadata.
CREATE TABLE {{schema}}.photo_description_explicit_waiters (
    waiter_id TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.rendition_job_waiters(waiter_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);
CREATE TABLE {{schema}}.photo_face_scans (
    content_version_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    detector_fingerprint TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (content_version_id, detector_fingerprint)
);
CREATE INDEX visual_preview_generations_ready
    ON {{schema}}.visual_preview_generations(recipe_fingerprint, content_version_id) WHERE state='ready';

-- Disposable vector indexes. Each generation indexes one vector space
-- through Kit's pgvector store; its generation_id is the Kit generation key.
-- vector_index_sets is Kit's documents table: one row per indexed vector set.
-- Kit's generations, stamps and chunks tables need pgvector, so setup adds
-- them from vector_store.sql only when the extension is available.
CREATE TABLE {{schema}}.vector_index_generations (
    generation_id TEXT COLLATE "C" PRIMARY KEY,
    vector_space_id TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1,
    reclaiming BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX vector_index_generations_space
    ON {{schema}}.vector_index_generations(vector_space_id, generation_id);
CREATE TABLE {{schema}}.vector_index_heads (
    vector_space_id TEXT COLLATE "C" PRIMARY KEY,
    generation_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.vector_index_generations(generation_id) DEFERRABLE INITIALLY IMMEDIATE,
    source_manifest_checksum TEXT COLLATE "C" NOT NULL,
    row_count BIGINT NOT NULL
);
CREATE TABLE {{schema}}.vector_index_sets (
    set_key BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    generation_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.vector_index_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    vector_set_id TEXT COLLATE "C" NOT NULL,
    vector_space_id TEXT COLLATE "C" NOT NULL,
    content TEXT COLLATE "C" NOT NULL DEFAULT '',
    revision BIGINT NOT NULL DEFAULT 1,
    UNIQUE (generation_id, vector_set_id)
);
CREATE INDEX vector_index_sets_generation
    ON {{schema}}.vector_index_sets(generation_id, set_key);

-- Disposable vector-index build and recovery state.
CREATE TABLE {{schema}}.vector_index_build_jobs (
    vector_space_id TEXT COLLATE "C" PRIMARY KEY,
    source_manifest_checksum TEXT COLLATE "C" NOT NULL,
    owner BYTEA NOT NULL,
    fencing_token BIGINT NOT NULL,
    lease_expires_at TEXT COLLATE "C" NOT NULL
);
CREATE TABLE {{schema}}.vector_index_reader_leases (
    lease_id TEXT COLLATE "C" PRIMARY KEY,
    generation_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.vector_index_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    owner BYTEA NOT NULL,
    fencing_token BIGINT NOT NULL,
    lease_expires_at TEXT COLLATE "C" NOT NULL
);
CREATE INDEX vector_index_reader_leases_generation
    ON {{schema}}.vector_index_reader_leases(generation_id, lease_expires_at);
CREATE TABLE {{schema}}.vector_index_unavailable_coverage (
    vector_space_id TEXT COLLATE "C" NOT NULL,
    source_manifest_checksum TEXT COLLATE "C" NOT NULL,
    embedding_set_id TEXT COLLATE "C" NOT NULL,
    vector_set_id TEXT COLLATE "C" NOT NULL,
    payload_blob_hash TEXT COLLATE "C" NOT NULL,
    external_reembedding_required BIGINT NOT NULL,
    PRIMARY KEY (vector_space_id, source_manifest_checksum, embedding_set_id)
);
CREATE TABLE {{schema}}.vector_index_unsupported_spaces (
    vector_space_id TEXT COLLATE "C" PRIMARY KEY,
    source_manifest_checksum TEXT COLLATE "C" NOT NULL,
    reason TEXT COLLATE "C" NOT NULL,
    recorded_at TEXT COLLATE "C" NOT NULL
);

CREATE INDEX custodian_assignments_person ON {{schema}}.custodian_assignments(person_id, scope_kind);

CREATE INDEX document_people_person ON {{schema}}.document_people(person_id, content_version_id);

CREATE INDEX person_candidate_state
    ON {{schema}}.person_match_candidates(state, created_at, candidate_id);

CREATE INDEX persons_name_folded ON {{schema}}.persons(display_name_folded, person_id);

CREATE INDEX person_document_assertions_person ON {{schema}}.person_document_assertions(person_id, role, action, recorded_at);

CREATE INDEX person_external_alias_target
    ON {{schema}}.person_external_uid_aliases(system, archive_id, surviving_uid);

CREATE INDEX person_external_person ON {{schema}}.person_external_identities(person_id);

CREATE INDEX person_identities_person ON {{schema}}.person_identities(person_id, kind);

CREATE INDEX person_identities_value
    ON {{schema}}.person_identities(value_normalized, kind, scope_kind, scope_value, person_id);

CREATE INDEX photo_faces_assertion ON {{schema}}.photo_faces(assertion_id,content_version_id);

-- Sealed delivery, retained representations and Bates artifact discovery.
CREATE INDEX bates_allocations_namespace ON {{schema}}.bates_allocations(namespace_id,start_sequence);
CREATE INDEX bates_artifact_pages_label ON {{schema}}.bates_artifact_pages(label);
CREATE INDEX bates_artifacts_history ON {{schema}}.bates_artifacts(created_at,artifact_id);
CREATE INDEX collection_snapshot_representations_version ON {{schema}}.collection_snapshot_representations(content_version_id);
CREATE INDEX package_preflights_expiry ON {{schema}}.package_preflights(expires_at);
CREATE INDEX packages_history ON {{schema}}.packages(predecessor_package_id,created_at,package_id);

CREATE INDEX package_import_jobs_pending ON {{schema}}.package_import_jobs(state,id);
CREATE INDEX package_labels_lookup ON {{schema}}.package_labels(label,provenance,package_id);

CREATE INDEX export_jobs_pending ON {{schema}}.export_jobs(state,id);

CREATE TABLE {{schema}}.storage_operation_stores (
    operation_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.storage_operations(operation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    store_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.blob_stores(store_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    role TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (operation_id,store_id)
);
CREATE INDEX storage_operation_stores_store ON {{schema}}.storage_operation_stores(store_id,operation_id);

-- Local derived membership revisions fence cached reader source checks.
CREATE TABLE {{schema}}.vector_membership_epochs (
    vector_space_id TEXT COLLATE "C" PRIMARY KEY,
    revision BIGINT NOT NULL
);

CREATE INDEX nodes_search ON {{schema}}.nodes USING GIN (to_tsvector('pg_catalog.simple', {{schema}}.lexical_text(name)));
CREATE INDEX extracted_text_search ON {{schema}}.extracted_text USING GIN (search_vector);
CREATE INDEX rendition_lexical_search ON {{schema}}.rendition_lexical_index USING GIN (search_vector);
