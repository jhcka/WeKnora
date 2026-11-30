ALTER TABLE knowledges
    ADD COLUMN delete_cleanup_pending BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE knowledges
    ADD COLUMN delete_cleanup_image_info TEXT NOT NULL DEFAULT '';
