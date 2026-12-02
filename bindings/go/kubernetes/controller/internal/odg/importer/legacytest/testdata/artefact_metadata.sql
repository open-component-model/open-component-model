-- The table artefact_metadata of odg-core, as its SQLAlchemy model creates it on PostgreSQL.
--
-- Derived from odg-core at commit d8aa2fcb7dd97fdac1db52d1fd9b1a8ccf7949ed,
-- src/deliverydb/model.py lines 18-71 (class ArtefactMetaData and the index below it):
-- sa.CHAR -> CHAR, sa.String -> VARCHAR, sa.DateTime(timezone=True) -> TIMESTAMP WITH TIME ZONE,
-- sa.JSON -> JSON, sa.Date -> DATE. The index has the name SQLAlchemy gives an index without one.
CREATE TABLE artefact_metadata (
	id CHAR(32) NOT NULL,
	creation_date TIMESTAMP WITH TIME ZONE DEFAULT now(),
	type VARCHAR(64),
	component_name VARCHAR(256),
	component_version VARCHAR(64),
	artefact_kind VARCHAR(32),
	artefact_name VARCHAR(128),
	artefact_version VARCHAR(64),
	artefact_type VARCHAR(64),
	artefact_extra_id_normalised VARCHAR(1024),
	artefact_extra_id JSON,
	meta JSON,
	data JSON,
	data_key CHAR(40),
	datasource VARCHAR(64),
	referenced_type VARCHAR(64),
	discovery_date DATE,
	allowed_processing_time VARCHAR(16),
	PRIMARY KEY (id)
);

CREATE INDEX ix_artefact_metadata_component_name
	ON artefact_metadata (component_name, component_version, type, artefact_type);
