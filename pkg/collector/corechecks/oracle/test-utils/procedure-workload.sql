-- Run once in a disposable application schema with CREATE TABLE/PROCEDURE.
whenever sqlerror exit failure
create table dbm_procedure_mutex (id number primary key, value number);
insert into dbm_procedure_mutex values (1, 0);
commit;
create or replace function dbm_pause(n number) return number as
begin
  dbms_session.sleep(n);
  return 1;
end;
/
create or replace procedure dbm_child as
  n number;
begin
  select count(*) into n from dual where dbm_pause(8) = 1;
  update dbm_procedure_mutex set value = dbm_pause(8) where id = 1;
end;
/
create or replace procedure dbm_parent as
  n number;
begin
  select value into n from dbm_procedure_mutex where id = 1 for update;
  dbm_child;
  dbms_session.sleep(8);
  commit;
end;
/

create or replace package dbm_package as
  procedure run;
end;
/
create or replace package body dbm_package as
  procedure run as
    local_value varchar2(100) := 'application-secret';
  begin
    dbm_parent;
  end;
end;
/
