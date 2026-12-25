-- Search ignores case and Latin and Greek accents and keeps й apart from и.
-- Stored vectors and the name index are recomputed with the new rule.
-- kit's search/textmatch.Fold in SQL, so stored and typed text match whatever
-- their case and accents. A test compares it with Fold over every character.
-- Marks are dropped only after Latin and Greek letters, plus the dots of ё.
CREATE FUNCTION {{schema}}.match_text(value TEXT) RETURNS TEXT
LANGUAGE SQL IMMUTABLE PARALLEL SAFE
RETURN (CASE WHEN octet_length(value)=length(value) THEN lower(value COLLATE "und-x-icu") ELSE
 normalize(translate(replace(lower(regexp_replace(regexp_replace(
  normalize(CASE WHEN value ~ U&'[\FF10-\FF5A\FB00-\FB06]' THEN
   replace(replace(replace(replace(replace(replace(replace(translate(value,
   U&'\FF21\FF22\FF23\FF24\FF25\FF26\FF27\FF28\FF29\FF2A\FF2B\FF2C\FF2D\FF2E\FF2F\FF30\FF31\FF32\FF33\FF34\FF35\FF36\FF37\FF38\FF39\FF3A\FF41\FF42\FF43\FF44\FF45\FF46\FF47\FF48\FF49\FF4A\FF4B\FF4C\FF4D\FF4E\FF4F\FF50\FF51\FF52\FF53\FF54\FF55\FF56\FF57\FF58\FF59\FF5A\FF10\FF11\FF12\FF13\FF14\FF15\FF16\FF17\FF18\FF19',
   'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789'),U&'\FB00','ff'),U&'\FB01','fi'),U&'\FB02','fl'),U&'\FB03','ffi'),U&'\FB04','ffl'),U&'\FB05','st'),U&'\FB06','st')
  ELSE value END,NFD),
  U&'(?<=[A-Za-z\00AA\00BA\00C6-\00D0\00D8-\00F0\00F8-\02B8\02E0-\02E4\0370-\0373\0376-\0377\037A-\037F\0391-\03A1\03A3-\03E1\03F0-\03F5\03F7-\03FF\1D00-\1D2A\1D2C-\1D77\1D79-\1DBF\1E9A-\1EFF\2071\207F\2090-\209C\2132\214E\2183-\2184\2C60-\2C7F\A722-\A787\A78B-\A7DC\A7F1-\A7FF\AB30-\AB5A\AB5C-\AB69\FB00-\FB06\FF21-\FF3A\FF41-\FF5A\+010780-\+010785\+010787-\+0107B0\+0107B2-\+0107BA\+01DF00-\+01DF1E\+01DF25-\+01DF2A])[\0300-\036F\1AB0-\1AFF\1DC0-\1DFF\20D0-\20FF\FE20-\FE2F]+','','g'),
  U&'(?<=[\0435\0415])\0308','','g') COLLATE "und-x-icu"),
  U&'\00DF','ss'),U&'\00F8\0111\0142\03C2',U&'odl\03C3'),NFC) END) COLLATE "default";

CREATE OR REPLACE FUNCTION {{schema}}.lexical_text(value TEXT) RETURNS TEXT
LANGUAGE SQL IMMUTABLE PARALLEL SAFE
RETURN regexp_replace({{schema}}.match_text(value),'[[:punct:][:space:]]+',' ','g');

UPDATE {{schema}}.extracted_text SET search_text=search_text WHERE search_text<>'';
UPDATE {{schema}}.rendition_lexical_index SET search_text=search_text WHERE search_text<>'';
REINDEX INDEX {{schema}}.nodes_search;
