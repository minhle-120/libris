-- Indexes on the columns other tables' foreign keys reference, so a delete is
-- an index lookup instead of a full scan.
--
-- The one that mattered: segments.asset_id. A source's assets go with it when
-- the source is deleted (ON DELETE CASCADE), and every asset row then fires
-- ON DELETE SET NULL on the segments pointing at it. Without an index each of
-- those is a scan of the whole segments table — which carries every embedding
-- blob in the database — so deleting one PDF with ~1500 page rasters measured
-- two minutes, and anything waiting on the write lock answered "database is
-- locked" once its busy timeout ran out. The other two are the same shape at
-- smaller scale: a notebook's chats, a source's assets.
CREATE INDEX segments_asset ON segments (asset_id);
CREATE INDEX assets_source  ON assets (source_id);
CREATE INDEX chats_notebook ON chats (notebook_id);
