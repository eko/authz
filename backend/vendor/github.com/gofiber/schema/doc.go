// Copyright 2012 The Gorilla Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

/*
Package gofiber/schema fills a struct with form values.

The basic usage is really simple. Given this struct:

	type Person struct {
		Name  string
		Phone string
	}

...we can fill it passing a map to the Decode() function:

	values := map[string][]string{
		"Name":  {"John"},
		"Phone": {"999-999-999"},
	}
	person := new(Person)
	decoder := schema.NewDecoder()
	decoder.Decode(person, values)

This is just a simple example and it doesn't make a lot of sense to create
the map manually. Typically it will come from a http.Request object and
will be of type url.Values, http.Request.Form, or http.Request.MultipartForm:

	func MyHandler(w http.ResponseWriter, r *http.Request) {
		err := r.ParseForm()

		if err != nil {
			// Handle error
		}

		decoder := schema.NewDecoder()
		// r.PostForm is a map of our POST form values
		err = decoder.Decode(person, r.PostForm)

		if err != nil {
			// Handle error
		}

		// Do something with person.Name or person.Phone
	}

Note: it is a good idea to set a Decoder instance as a package global,
because it caches meta-data about structs, and an instance can be shared safely:

	var decoder = schema.NewDecoder()

To define custom names for fields, use a struct tag "schema". To not populate
certain fields, use a dash for the name and it will be ignored:

	type Person struct {
		Name  string `schema:"name"`  // custom name
		Phone string `schema:"phone"` // custom name
		Admin bool   `schema:"-"`     // this field is never set
	}

The supported field types in the destination struct are:

  - bool
  - float variants (float32, float64)
  - int variants (int, int8, int16, int32, int64)
  - string
  - uint variants (uint, uint8, uint16, uint32, uint64)
  - struct
  - a type with a registered converter or a TextUnmarshaler implementation,
    whatever its kind, such as net.IP or a map type
  - a pointer to one of the above types
  - a slice or a pointer to a slice of one of the above types

Non-supported types are simply ignored, however custom types can be registered
to be converted. A converter registered with RegisterConverter returns an
invalid reflect.Value for a value it cannot convert, and the ConversionError
then gives no reason. One registered with RegisterConverterE returns an error
instead, which the ConversionError keeps as its Err. A registered converter
takes priority over the type's TextUnmarshaler implementation, both for a
single value and for each element of a slice.

To fill nested structs, keys must use a dotted notation as the "path" for the
field. So for example, to fill the struct Person below:

	type Phone struct {
		Label  string
		Number string
	}

	type Person struct {
		Name  string
		Phone Phone
	}

...the source map must have the keys "Name", "Phone.Label" and "Phone.Number".
This means that an HTML form to fill a Person struct must look like this:

	<form>
		<input type="text" name="Name">
		<input type="text" name="Phone.Label">
		<input type="text" name="Phone.Number">
	</form>

Single values are filled using the last value for a key from the source map.
Slices are filled using all values for a key from the source map. So to fill
a Person with multiple Phone values, like:

	type Person struct {
		Name   string
		Phones []Phone
	}

...an HTML form that accepts three Phone values would look like this:

	<form>
		<input type="text" name="Name">
		<input type="text" name="Phones.0.Label">
		<input type="text" name="Phones.0.Number">
		<input type="text" name="Phones.1.Label">
		<input type="text" name="Phones.1.Number">
		<input type="text" name="Phones.2.Label">
		<input type="text" name="Phones.2.Number">
	</form>

Notice that the slice index is required only for slices of structs, and for
slices of arrays of structs that unmarshal themselves.
This is needed for disambiguation: if the nested struct also had a slice
field, we could not translate multiple values to it if we did not use an
index for the parent struct.

A map field with string keys is filled one entry per key, from keys of the
form "<field>.<key>". So to fill a Person with arbitrary attributes, like:

	type Person struct {
		Name       string
		Attributes map[string]string
	}

...the source map could have the keys "Name", "Attributes.eyes" and
"Attributes.hair". Everything after the field name is the map key, kept exactly
as sent. Map values are decoded like fields of the value type. They can be
scalars, types with a converter or a TextUnmarshaler, and pointers to or slices
of those.

There's also the possibility to create a custom type that implements the
TextUnmarshaler interface, and in this case there's no need to register
a converter, like:

	type Person struct {
	  Emails []Email
	}

	type Email struct {
	  *mail.Address
	}

	func (e *Email) UnmarshalText(text []byte) (err error) {
		e.Address, err = mail.ParseAddress(string(text))
		return
	}

...an HTML form that accepts three Email values would look like this:

	<form>
		<input type="email" name="Emails.0">
		<input type="email" name="Emails.1">
		<input type="email" name="Emails.2">
	</form>

A struct type with a converter or a TextUnmarshaler, like Email, is decoded as
a whole from its field's own key, and so is a multipart file field. A key below
one, like "Emails.0.Name", is an unknown key. The same goes for a slice type
with a converter or a TextUnmarshaler of its own, even a slice of structs, so
"Recipients.0.Address" is an unknown key too.

In a slice, a struct with a converter or a TextUnmarshaler is decoded from the
key naming its index, and so is an array of structs that unmarshals itself. A
slice of any other type that unmarshals itself, like []net.IP, is decoded from
the field's own key, one element per value.
*/
package schema
